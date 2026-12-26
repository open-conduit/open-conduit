package git

import (
	"context"
	"errors"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/open-conduit/open-conduit/extension"
)

// A Git host that is down refuses nothing: it gives a 5xx, or no answer at all.
// An acquisition that failed over one says so (extension.OutageError), so the
// Work waits for the host rather than spending its retries. One that could do
// without the host, from what the checkout has already, doesn't fail.

// httpRefused is the status git was refused with over HTTP, by git itself or by
// the toolbelt's git transport (extension.GitTransport), which carries a
// hosted run's git.
var httpRefused = regexp.MustCompile(`(?:returned error:|RPC failed; HTTP|git_upstream: \S+ answered) (\d{3})\b`)

// noAnswer is how git, curl, ssh and that transport word a host that couldn't
// be reached or cut the connection off. Git's own "Could not read from remote
// repository" isn't here: it says the same of a key that was refused.
var noAnswer = regexp.MustCompile(`could not (?:reach|be reached)|Could not resolve (?:host|proxy|hostname)|Failed to connect to|Couldn't connect to server|Empty reply from server|(?:Recv|Send) failure|SSL_ERROR_SYSCALL|Operation timed out|Connection timed out|Connection reset by|Connection closed by|ssh: connect to host|RPC failed; curl|unexpected disconnect while reading|the remote end hung up unexpectedly|early EOF`)

// unanswered reports whether what git wrote says that the host didn't answer.
// The status decides when there is one: a refused request ends in a connection
// that hung up too.
func unanswered(said string) bool {
	if m := httpRefused.FindStringSubmatch(said); m != nil {
		status, _ := strconv.Atoi(m[1])
		return status == 408 || status >= 500
	}
	return noAnswer.MatchString(said)
}

// outageLog keeps the first command of an acquisition whose host didn't answer.
// The acquisition may carry on without it and fail later for the lack of what
// it was to bring.
type outageLog struct {
	mu   sync.Mutex
	said string
}

type outageLogKey struct{}

func withOutageLog(ctx context.Context) (context.Context, *outageLog) {
	log := &outageLog{}
	return context.WithValue(ctx, outageLogKey{}, log), log
}

// noteUnanswered records what a git command wrote as it failed, if that says
// the host didn't answer.
func noteUnanswered(ctx context.Context, said string) {
	log, _ := ctx.Value(outageLogKey{}).(*outageLog)
	if log == nil || !unanswered(said) {
		return
	}
	log.mu.Lock()
	defer log.mu.Unlock()
	if log.said == "" {
		log.said = firstLine(redact(said))
	}
}

func (l *outageLog) met() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.said
}

// asOutage is err, which an acquisition for cfg failed with, as the outage it
// comes from, when a command of it found the host not answering. A failure that
// has a cause of its own keeps it.
func (p *Provider) asOutage(ctx context.Context, cfg Config, log *outageLog, err error) error {
	var git *gitError
	var site *siteError
	said := log.met()
	if said == "" || !errors.As(err, &git) && !errors.As(err, &site) || ctx.Err() != nil {
		return err
	}
	for _, own := range ownCause {
		if errors.Is(err, own) {
			return err
		}
	}
	remote := cfg.Repository
	if remote == "" {
		checkout, cerr := p.checkout(ctx, cfg)
		if cerr != nil {
			return err
		}
		if remote, cerr = p.git(ctx, checkout, "remote", "get-url", cfg.Remote); cerr != nil {
			return err
		}
	}
	host := hostOf(remote)
	if host == "" {
		return err
	}
	return &extension.OutageError{Service: host, Reason: said}
}

// hostOf is the host a remote's URL names, with its port when it gives one: ""
// for one on this machine's disk.
func hostOf(remote string) string {
	if strings.Contains(remote, "://") {
		u, err := url.Parse(remote)
		if err != nil || u.Scheme == "file" || !extension.ValidService(u.Host) {
			return ""
		}
		return strings.ToLower(u.Host)
	}
	// scp-style: [user@]host:path, whose colon comes before any slash.
	host, _, ok := strings.Cut(remote, ":")
	if !ok || strings.Contains(host, "/") {
		return ""
	}
	if _, after, has := strings.Cut(host, "@"); has {
		host = after
	}
	if !extension.ValidService(host) {
		return ""
	}
	return strings.ToLower(host)
}
