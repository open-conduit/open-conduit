package git

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/extension"
)

// readTimeout bounds a read at a site. The host's own bound is a little longer.
const readTimeout = 25 * time.Second

// maxReadOutput bounds what git says of the files asked for, with what it says
// around each.
const maxReadOutput = 2 * extension.MaxResourceFiles

// ReadResource reads files of the repository at a commit, with no workspace
// (extension.ResourceReader). It reads them from the checkout's history, not
// its files, and fetches the commit first when the checkout doesn't have it:
// the look that found it (lookBase) brought nothing. A repository with no
// checkout is read from the launch's site (readAway).
func (p *Provider) ReadResource(ctx context.Context, r extension.ResourceRead) (map[string]string, error) {
	ctx = withHostEnv(ctx, r.HostEnv)
	cfg, err := ParseConfig(r.Config.Data)
	if err != nil {
		return nil, errors.Join(extension.ErrInvalid, err)
	}
	if !commitID.MatchString(r.Version) {
		return nil, fmt.Errorf("%w: a version that isn't a commit", extension.ErrInvalid)
	}
	files := extension.ResourceFileNames(r.Files)
	if cfg.Repository != "" {
		return p.readAway(ctx, cfg, r, files)
	}
	checkout, err := p.checkout(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if _, err = p.git(ctx, checkout, "cat-file", "-e", r.Version+"^{commit}"); err != nil {
		if !answered(err) {
			return nil, err
		}
		base, err := p.base(ctx, cfg, checkout)
		if err != nil {
			return nil, err
		}
		if _, _, err = p.fetchBase(ctx, checkout, cfg.Remote, base); err != nil {
			return nil, readFailed(err)
		}
		unlock := p.lock("repo:" + checkout)
		err = p.hasVersion(ctx, checkout, cfg.Remote, r.Version)
		unlock()
		if err != nil {
			return nil, readFailed(err)
		}
	}
	names, err := p.filesAt(ctx, checkout, r.Version, files)
	if err != nil || len(names) == 0 {
		return nil, err
	}
	var specs strings.Builder
	for _, name := range names {
		fmt.Fprintf(&specs, "%s:%s\n", r.Version, name)
	}
	out, err := p.gitFed(ctx, checkout, specs.String(), "cat-file", "--batch", "--follow-symlinks")
	if err != nil {
		return nil, err
	}
	return textFiles(names, out)
}

// readFailed is a read that couldn't reach the version, in words for a person.
func readFailed(err error) error {
	if errors.Is(err, extension.ErrResourceVersion) {
		return err
	}
	return &extension.OperationError{Code: "fetch_failed", Message: "the project's files couldn't be read: " + firstLine(err.Error())}
}

// filesAt is files with each directory of them, by its name ending in /,
// replaced by the files beneath it at the commit.
func (p *Provider) filesAt(ctx context.Context, dir, version string, files []string) ([]string, error) {
	var names []string
	for _, f := range files {
		path, isDir := strings.CutSuffix(f, "/")
		if !isDir {
			names = append(names, f)
			continue
		}
		// By way of cat-file, which follows a link to the directory.
		out, err := p.gitFed(ctx, dir, version+":"+path+"\n", "cat-file", "--batch-check=%(objecttype) %(objectname)", "--follow-symlinks")
		if err != nil {
			return nil, err
		}
		tree, ok := strings.CutPrefix(firstLine(string(out)), "tree ")
		if !ok {
			continue
		}
		if out, err = p.gitFed(ctx, dir, "", "ls-tree", "-r", "-z", "--name-only", tree); err != nil {
			return nil, err
		}
		for _, name := range strings.Split(string(out), "\x00") {
			if extension.ResourceFileName(name) {
				names = append(names, f+name)
			}
		}
	}
	return names, nil
}

// gitFed runs git in the checkout with stdin, and returns what it prints as it
// is, up to maxReadOutput.
func (p *Provider) gitFed(ctx context.Context, checkout, stdin string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, p.o.Git, append([]string{"-C", checkout}, args...)...)
	env := p.gitEnv(ctx)
	var out boundedBuffer
	var stderr bytes.Buffer
	cmd.Env, cmd.Stdin, cmd.Stdout, cmd.Stderr, cmd.WaitDelay = env, strings.NewReader(stdin), &out, &stderr, time.Second
	err := cmd.Run()
	switch {
	case out.over:
		return nil, extension.ErrFileTooLarge
	case err != nil:
		return nil, newGitError(ctx, args[0], stderr.String(), err, env)
	}
	return out.Bytes(), nil
}

// boundedBuffer refuses what would take it over maxReadOutput, which ends the
// command that writes it.
type boundedBuffer struct {
	bytes.Buffer
	over bool
}

func (b *boundedBuffer) Write(data []byte) (int, error) {
	if b.over = b.over || b.Len()+len(data) > maxReadOutput; b.over {
		return 0, extension.ErrFileTooLarge
	}
	return b.Buffer.Write(data)
}

// textFiles reads the output of git cat-file --batch --follow-symlinks for
// names, in their order: those that are files of text.
func textFiles(names []string, out []byte) (map[string]string, error) {
	files, size := map[string]string{}, 0
	for _, name := range names {
		head, rest, ok := bytes.Cut(out, []byte("\n"))
		if !ok {
			return nil, errors.New("git cat-file stopped early")
		}
		if out = rest; bytes.HasSuffix(head, []byte(" missing")) {
			continue
		}
		// "<id> <type> <size>" and the contents, or for a link that leads
		// nowhere in the repository, how, its length and its text.
		fields := strings.Fields(string(head))
		n, err := 0, error(nil)
		if len(fields) > 1 {
			n, err = strconv.Atoi(fields[len(fields)-1])
		}
		if len(fields) < 2 || err != nil || n < 0 || len(out) <= n {
			return nil, errors.New("git cat-file said something else")
		}
		text := string(out[:n])
		if out = out[n+1:]; len(fields) != 3 || fields[1] != "blob" || !extension.ResourceText(text) {
			continue
		}
		if size += n; size > extension.MaxResourceFiles {
			return nil, extension.ErrFileTooLarge
		}
		files[name] = text
	}
	return files, nil
}

// readAway is ReadResource for a repository with no checkout on the host. It is
// read from the site of the launch that waits, as newest looks at it, since git
// signs in through that launch's toolbelt.
func (p *Provider) readAway(ctx context.Context, cfg Config, r extension.ResourceRead, files []string) (map[string]string, error) {
	if r.Site == nil {
		return nil, &extension.OperationError{Code: "no_clone", Message: "the repository is cloned on the machine a run executes on, so its files can't be read while there is no clone"}
	}
	if len(files) == 0 {
		return nil, nil
	}
	res, err := siteResult(ctx, r.Site, readTimeout, nil, siteScriptFiles, append([]string{cfg.Repository, r.Version}, files...)...)
	if err != nil {
		if goneVersion.MatchString(err.Error()) {
			return nil, fmt.Errorf("%w: commit %s", extension.ErrResourceVersion, r.Version)
		}
		return nil, readFailed(err)
	}
	if res.Truncated {
		return nil, extension.ErrFileTooLarge
	}
	head, out, ok := bytes.Cut(res.Stdout, []byte("\n\n"))
	if !ok {
		return nil, nil
	}
	return textFiles(strings.Split(string(head), "\n"), out)
}

var _ extension.ResourceReader = (*Provider)(nil)
