package github

import (
	"archive/tar"
	"bytes"
	"compress/flate"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

// OpFileSearch finds text in the repository's files at a commit. It reads
// the files themselves, from the archive GitHub makes of a commit, and not
// GitHub's code search: that covers only the default branch, so it can't
// answer at the Work's version, leaves files out without saying so, matches
// words rather than text and allows a few calls a minute. An archive has no
// history, so it takes seconds where a clone can take minutes.
const OpFileSearch = "github.file.search"

const (
	// maxArchive and maxUnpacked bound the archive a search reads, as it is
	// sent and unpacked.
	maxArchive  = 256 << 20
	maxUnpacked = 2 << 30
	// maxPack bounds the text kept of the archives last read, compressed. A
	// repository with more is searched all the same, but its archive is read
	// again for each search.
	maxPack = 64 << 20
	// maxMatchText is how much of a matching line is shown, around the
	// match.
	maxMatchText = 300
	// maxUnsearched is how many of the files a search left out it names, and
	// unsearchedRoom what their names may take of a reply.
	maxUnsearched  = 20
	unsearchedRoom = maxReply / 8
)

type fileSearchInput struct {
	Text       string   `json:"text" doc:"what to find, within a line: exact text, or with regexp a regular expression"`
	Regexp     bool     `json:"regexp,omitempty" doc:"take text as a regular expression (RE2 syntax), such as \\bparse\\w*\\("`
	IgnoreCase bool     `json:"ignore_case,omitempty" doc:"match upper and lower case alike"`
	Paths      []string `json:"paths,omitempty" doc:"only these files, or the files under these directories; every file if omitted"`
	Commit     string   `json:"commit,omitempty" doc:"the SHA of the commit to search; if omitted, this Work's version of the repository, or when it has none the head of the PR it is for, else of the base branch"`
	Repo       string   `json:"repo,omitempty" doc:"the repository (owner/name), which may be another that read_repos lists; defaults to this Work's own, else this project's only one"`
	Next       string   `json:"next,omitempty" doc:"the next value of the page before, with the same other inputs, to read on"`
}

// foundFile is one file's matching lines, each after its number as
// github.file.view gives them.
type foundFile struct {
	Path string `json:"path"`
	Text string `json:"text"`
}

// fileSearch is github.file.search: every line of the repository's text
// files at a commit that matches, a page at a time.
func (t *Tools) fileSearch(ctx context.Context, b *bound, data json.RawMessage) (any, error) {
	var in fileSearchInput
	if err := decode(data, &in); err != nil {
		return nil, err
	}
	if in.Text == "" {
		return nil, refuse("missing_field", "text is required")
	}
	if strings.ContainsAny(in.Text, "\r\n") {
		return nil, refuse("invalid_input", "text is matched within one line, so it can't have a line break")
	}
	pattern := in.Text
	if !in.Regexp {
		pattern = regexp.QuoteMeta(pattern)
	}
	if in.IgnoreCase {
		pattern = "(?i)" + pattern
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return nil, refuse("invalid_input", "text isn't a regular expression this takes (RE2 syntax): %s", safeDecodeError(err))
	}
	src, err := t.readSource(ctx, b, in.Repo)
	if err != nil {
		return nil, err
	}
	repo, paths := src.Settings.Repo, cleanPaths(in.Paths)
	next := readNext{key: readKey(OpFileSearch, repo, append([]string{in.Text, strconv.FormatBool(in.Regexp), strconv.FormatBool(in.IgnoreCase), strings.ToLower(strings.TrimSpace(in.Commit))}, paths...)...)}
	var at version
	if in.Next != "" {
		if next, err = parseNext(OpFileSearch, in.Next, next.key, 1); err != nil {
			return nil, err
		}
		at.sha = next.commits[0]
	} else if at, err = t.versionOf(ctx, b, src, in.Commit); err != nil {
		return nil, err
	}
	next.commits = []string{at.sha}

	wanted := func(path string) bool {
		if len(paths) == 0 {
			return true
		}
		for _, want := range paths {
			if under(path, want) {
				return true
			}
		}
		return false
	}
	literal := []byte(nil)
	if !in.Regexp && !in.IgnoreCase {
		literal = []byte(in.Text)
	}
	out := at.in(map[string]any{"repo": repo})
	files, room, full := []foundFile{}, replyRoom(out, nil)-unsearchedRoom, false
	searched, total, shown, matched := 0, 0, 0, 0
	p, err := t.textFiles(ctx, src, at.sha, wanted, func(path string, content []byte) {
		searched++
		if literal != nil && !bytes.Contains(content, literal) {
			return
		}
		var text strings.Builder
		before := total
		for n := 1; len(content) > 0; n++ {
			var line []byte
			line, content, _ = bytes.Cut(content, []byte("\n"))
			line = bytes.TrimSuffix(line, []byte("\r"))
			found := re.FindIndex(line)
			if found == nil {
				continue
			}
			total++
			if total <= next.item || full {
				continue
			}
			l := fmt.Sprintf("%6d %s\n", n, excerpt(line, found[0], found[1]))
			cost := textSize(l)
			if text.Len() == 0 {
				cost += jsonSize(foundFile{Path: path}, 3)
			}
			if cost > room && shown > 0 {
				full = true
				continue
			}
			room -= cost
			shown++
			text.WriteString(l)
		}
		if total > before {
			matched++
		}
		if text.Len() > 0 {
			files = append(files, foundFile{path, text.String()})
		}
	})
	if err != nil {
		return nil, err
	}

	out["files"], out["total_matches"], out["matched_files"], out["searched_files"] = files, total, matched, searched
	var notes []string
	if searched == 0 && len(paths) > 0 {
		notes = append(notes, "paths match no text file at this commit")
	}
	unsearched := 0
	names := []string{}
	for _, path := range p.unsearched {
		if wanted(path) {
			if unsearched++; len(names) < maxUnsearched {
				names = append(names, path)
			}
		}
	}
	if unsearched > 0 {
		out["unsearched"] = fitPaths(names, unsearchedRoom)
		notes = append(notes, fmt.Sprintf("%d files weren't searched, as they are over %d MiB or .gitattributes keeps them out of the repository's archives (export-ignore); unsearched names them, up to %d, and %s reads one", unsearched, maxFileView>>20, maxUnsearched, OpFileView))
	}
	if !p.whole {
		notes = append(notes, "the repository has too many files for GitHub to list at once, so this can't say whether its archive leaves any out (.gitattributes export-ignore)")
	}
	if full {
		next.item += shown
		out["next"] = next.String()
		notes = append(notes, fmt.Sprintf("%d more matches are left: call %s again with next to read on, or narrow it with paths", total-next.item, OpFileSearch))
	}
	out["complete"] = !full && unsearched == 0 && p.whole
	if len(notes) > 0 {
		out["note"] = strings.Join(notes, "; ")
	}
	return out, nil
}

// excerpt is a matching line as it is shown: whole, or cut to maxMatchText
// around the match, which is at from to to.
func excerpt(line []byte, from, to int) string {
	if len(line) <= maxMatchText {
		return strings.ToValidUTF8(string(line), "�")
	}
	start := max(0, min(from-(maxMatchText-min(to-from, maxMatchText))/2, len(line)-maxMatchText))
	end := start + maxMatchText
	for start > 0 && !utf8.RuneStart(line[start]) {
		start--
	}
	for end < len(line) && !utf8.RuneStart(line[end]) {
		end++
	}
	out := strings.ToValidUTF8(string(line[start:end]), "�")
	if start > 0 {
		out = "…" + out
	}
	if end < len(line) {
		out += "…"
	}
	return out
}

// pack is the text files a commit holds, each compressed. files is empty
// when they are too much to keep (partial).
type pack struct {
	files   []packedFile
	partial bool
	// unsearched are the files it leaves out: too large to read, or kept
	// out of the archive by the repository itself.
	unsearched []string
	// whole is false when GitHub couldn't list every file to compare the
	// archive with.
	whole bool
}

type packedFile struct {
	path string
	size int
	data []byte
}

func (p pack) size() int {
	n := 0
	for _, f := range p.files {
		n += f.weight()
	}
	for _, path := range p.unsearched {
		n += len(path)
	}
	return n
}

// weight is roughly the bytes a packed file takes.
func (f packedFile) weight() int { return len(f.data) + len(f.path) + 48 }

func (f packedFile) content() ([]byte, error) {
	out := bytes.NewBuffer(make([]byte, 0, f.size))
	_, err := io.Copy(out, flate.NewReader(bytes.NewReader(f.data)))
	return out.Bytes(), err
}

// textFiles calls visit with each text file of a commit that want takes,
// from the commit's archive or what is kept of it, and returns what it
// couldn't read (pack's unsearched and whole).
func (t *Tools) textFiles(ctx context.Context, src Source, sha string, want func(path string) bool, visit func(path string, content []byte)) (pack, error) {
	key := commitKey{src.Client, src.Settings.Repo, sha}
	kept, ok := t.reads.packs.get(key)
	if !ok {
		select {
		case t.reads.packing <- struct{}{}:
			defer func() { <-t.reads.packing }()
		case <-ctx.Done():
			return pack{}, ctx.Err()
		}
		// Another search may have read it meanwhile.
		kept, ok = t.reads.packs.get(key)
	}
	if ok {
		if err := src.stillHas(ctx, sha); err != nil {
			return pack{}, err
		}
		for _, f := range kept.files {
			if !want(f.path) {
				continue
			}
			content, err := f.content()
			if err = errors.Join(err, ctx.Err()); err != nil {
				return pack{}, err
			}
			visit(f.path, content)
		}
		return kept, nil
	}
	// What the commit holds, to say which files the archive leaves out.
	held, err := t.tree(ctx, src, sha)
	if err != nil {
		return pack{}, err
	}
	body, done, err := src.Client.Archive(ctx, src.Settings.Repo, sha)
	if IsStatus(err, http.StatusNotFound) {
		return pack{}, noSuchCommit(src, sha)
	}
	if err != nil {
		return pack{}, err
	}
	defer done()
	out, seen, err := readArchive(body, archiveLimits{maxArchive, maxUnpacked, maxPack}, func(path string, content []byte) {
		if want(path) {
			visit(path, content)
		}
	})
	switch {
	case errors.Is(err, errArchiveTooLarge):
		return pack{}, refuse("repository_too_large", "%s has too much in it to search this way; find the file with %s and read it with %s, or search a checkout", src.Settings.Repo, OpFileList, OpFileView)
	case ctx.Err() != nil:
		return pack{}, ctx.Err()
	case err != nil:
		return pack{}, errors.New("github: reading the repository's archive failed")
	}
	for _, e := range held.entries {
		if e.kind == kindFile && !seen[e.path] {
			out.unsearched = append(out.unsearched, e.path)
		}
	}
	out.whole = held.whole
	if !out.partial {
		t.reads.packs.put(key, out)
	}
	return out, nil
}

// archiveLimits bound an archive as it is sent and as it is unpacked, past
// which reading it fails, and the text kept of it.
type archiveLimits struct{ sent, unpacked, kept int64 }

var errArchiveTooLarge = errors.New("github: the archive is too large")

// limitedReader reads up to left bytes, then fails.
type limitedReader struct {
	r    io.Reader
	left int64
}

func (l *limitedReader) Read(p []byte) (int, error) {
	if l.left <= 0 {
		return 0, errArchiveTooLarge
	}
	n, err := l.r.Read(p[:min(int64(len(p)), l.left)])
	l.left -= int64(n)
	return n, err
}

// readArchive calls visit with each text file of a gzipped tar whose files
// are all in one directory, as GitHub's are, and packs them. seen are all
// it holds but the files too large to read, which nothing else would say
// were left out.
func readArchive(r io.Reader, limit archiveLimits, visit func(path string, content []byte)) (out pack, seen map[string]bool, err error) {
	unzipped, err := gzip.NewReader(&limitedReader{r, limit.sent})
	if err != nil {
		return pack{}, nil, err
	}
	// A small archive can unpack to far more than any repository holds.
	files := tar.NewReader(&limitedReader{unzipped, limit.unpacked})
	seen = map[string]bool{}
	var kept int64
	var packed bytes.Buffer
	deflate, _ := flate.NewWriter(&packed, flate.BestSpeed)
	for {
		h, err := files.Next()
		if errors.Is(err, io.EOF) {
			return out, seen, nil
		}
		if err != nil {
			return pack{}, nil, err
		}
		_, path, ok := strings.Cut(h.Name, "/")
		if !ok || path == "" || h.Typeflag != tar.TypeReg && h.Typeflag != tar.TypeSymlink {
			continue
		}
		if h.Typeflag == tar.TypeReg && h.Size > maxFileView {
			continue
		}
		seen[path] = true
		if h.Typeflag != tar.TypeReg {
			continue
		}
		content, err := io.ReadAll(files)
		if err != nil {
			return pack{}, nil, err
		}
		// Binary, as git tells.
		if bytes.IndexByte(content[:min(len(content), 8000)], 0) >= 0 {
			continue
		}
		visit(path, content)
		if out.partial {
			continue
		}
		packed.Reset()
		deflate.Reset(&packed)
		if _, err := deflate.Write(content); err != nil {
			return pack{}, nil, err
		}
		if err := deflate.Close(); err != nil {
			return pack{}, nil, err
		}
		f := packedFile{path, len(content), bytes.Clone(packed.Bytes())}
		if kept += int64(f.weight()); kept > limit.kept {
			out.files, out.partial = nil, true
			continue
		}
		out.files = append(out.files, f)
	}
}
