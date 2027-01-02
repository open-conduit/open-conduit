package slack

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/protocol"
)

// The files people attach to a thread's messages (issue #1583). A message's
// Event keeps a file's ID and name, or that Slack can't find it, and nothing
// more, so what else Slack says of it can change without making the message
// another observation. Slack pushes a message with only its files' IDs in a
// channel shared with another workspace, while a scan reads their names too, so
// Push asks for those first (wholeFiles). Whether a file can be read, and where
// from, is taken from the thread when a tool is called. That read is also what
// holds slack.file to the files of a thread the Work holds.

// MaxDownload bounds a file slack.file saves: what fits in the time a client
// gives one call, on an ordinary connection.
const MaxDownload = 100 << 20

// downloadTimeout bounds one file's transfer from Slack, within the minute a
// client gives the call.
const downloadTimeout = 50 * time.Second

// methodFile names a file's download in errors and rate limits, beside the
// Web API's methods.
const methodFile = "file download"

// SharedFile is a file as a message read from Slack carries it.
type SharedFile struct {
	File
	Mimetype string `json:"mimetype,omitempty"`
	Size     int64  `json:"size,omitempty"`
	// Mode is how Slack keeps the file: hosted, snippet or external, say, or
	// modeDeleted or modeHidden for one it no longer gives.
	Mode string `json:"mode,omitempty"`
	// Access is accessNotFound for a file Slack can't find, which it gives with
	// no mode, name or URL, and accessAsk for one it pushes with only its ID.
	Access string `json:"file_access,omitempty"`
	// IsExternal is that the file is kept outside Slack, at URLPrivate.
	IsExternal         bool   `json:"is_external,omitempty"`
	URLPrivate         string `json:"url_private,omitempty"`
	URLPrivateDownload string `json:"url_private_download,omitempty"`
}

const (
	modeExternal = "external"
	// modeDeleted and modeHidden are what is left of a file that was deleted,
	// and of one older than a free workspace shows.
	modeDeleted = "tombstone"
	modeHidden  = "hidden_by_limit"
	// accessNotFound is what Slack sent for a file that had been deleted (issue
	// #1601). It doesn't document the value, so a file the app may not see could
	// have it too.
	accessNotFound = "file_not_found"
	// accessAsk is a pushed file whose details have to be asked for, as every
	// file in a channel shared through Slack Connect is:
	// https://docs.slack.dev/apis/slack-connect/
	accessAsk = "check_file_info"
)

// inEvent is what a message's Event keeps of f.
func (f SharedFile) inEvent() File {
	return File{ID: f.ID, Name: f.Name, NotFound: f.Access == accessNotFound || f.Mode == modeDeleted}
}

// onlyID reports whether Slack gave no more of f than its ID.
func (f SharedFile) onlyID() bool { return f.Access == accessAsk }

// FileInfo reads a file's details (files.info, with files:read).
func (c *Client) FileInfo(ctx context.Context, id string) (SharedFile, error) {
	var out struct {
		File SharedFile `json:"file"`
	}
	err := c.call(ctx, "files.info", url.Values{"file": {id}}, nil, &out)
	return out.File, err
}

// wholeFiles is the pushed message m with the files Slack gave only the IDs of
// as a scan reads them, or the scan would take the message for a new version of
// itself and hand it on again (issue #1602).
//
// They are taken from the message as Slack returns it, which is what a scan
// reads. An app Slack lets read one thread a minute would wait long for that,
// so while it is rate limited each file is asked for instead. If neither can be
// had now, the delivery fails, and Slack makes it again. A message Slack refuses
// to return, or no longer has, is passed on as it came: a scan can't read it
// either.
func (g *Ingress) wholeFiles(ctx context.Context, channel string, m Message) (Message, error) {
	if g.c == nil || !observed[m.Subtype] || !tsPattern.MatchString(m.TS) || !slices.ContainsFunc(m.Files, SharedFile.onlyID) {
		return m, nil
	}
	thread := m.ThreadTS
	if thread == "" {
		thread = m.TS
	}
	whole := map[string]SharedFile{}
	messages, _, err := g.c.Thread(ctx, channel, thread, m.TS, m.TS)
	var limit *RateLimitError
	if errors.As(err, &limit) {
		for _, f := range m.Files {
			if !f.onlyID() {
				continue
			}
			info, infoErr := g.c.FileInfo(ctx, f.ID)
			if infoErr != nil || info.ID != f.ID || info.onlyID() {
				return m, err
			}
			whole[f.ID] = info
		}
	} else if _, refused := refusedBy(err); refused {
		return m, nil
	} else if err != nil {
		return m, err
	}
	for _, read := range messages {
		if read.TS == m.TS {
			for _, f := range read.Files {
				whole[f.ID] = f
			}
		}
	}
	m.Files = slices.Clone(m.Files)
	for i, f := range m.Files {
		if read, ok := whole[f.ID]; ok && f.onlyID() {
			m.Files[i] = read
		}
	}
	return m, nil
}

// errNotTheFile means Slack answered a download with something else: a
// sign-in page, which is how it refuses a token.
var errNotTheFile = errors.New("slack did not serve the file")

// servesFiles reports whether u is on a host that serves this workspace's
// files: Slack's file hosts, or the origin the Web API is called on. Only
// these are sent the token. An app chooses the URL of a file it keeps outside
// Slack, so a file's URL alone doesn't say it is Slack's.
func (c *Client) servesFiles(u *url.URL) bool {
	api, err := url.Parse(c.api)
	if err != nil || u.User != nil {
		return false
	}
	return fileHost(u, api) || sameOrigin(u, api)
}

// fileHost reports whether u is on one of Slack's own file hosts, for api's
// Slack. files-origin is where files sends a request it can't decide itself.
func fileHost(u, api *url.URL) bool {
	host, apiHost := strings.ToLower(u.Host), strings.ToLower(api.Host)
	return u.Scheme == "https" && u.User == nil &&
		slices.Contains([]string{"files.slack.com", "files-origin.slack.com", "files." + apiHost, "files-origin." + apiHost}, host)
}

func sameOrigin(a, b *url.URL) bool { return a.Scheme == b.Scheme && strings.EqualFold(a.Host, b.Host) }

// signedFileHost is where Slack sends some downloads on to, with a signature
// in the URL in place of the token.
const signedFileHost = "slack-files.com"

// followFile is a download's redirect rule. Slack doesn't document its
// redirects. A request without a valid token was seen to go from files to
// files-origin (issue #1601), and others report the same for files the token
// may read: files-origin then wants the token again, which net/http drops
// between hosts, and signedFileHost wants none. A redirect anywhere else isn't
// followed: it is to a sign-in page, which could pass for a text file. A token
// without FilesReadScope was seen to get one, to the workspace's own address,
// from both hosts.
func (c *Client) followFile(token string) func(*http.Request, []*http.Request) error {
	return func(next *http.Request, via []*http.Request) error {
		api, err := url.Parse(c.api)
		switch u := next.URL; {
		case err != nil || len(via) >= 5:
			return http.ErrUseLastResponse
		case fileHost(u, api) || sameOrigin(u, via[0].URL):
			next.Header.Set("Authorization", "Bearer "+token)
		case u.Scheme == "https" && strings.EqualFold(u.Host, signedFileHost):
			next.Header.Del("Authorization")
		default:
			return http.ErrUseLastResponse
		}
		return nil
	}
}

// fileURL is where Slack serves f's content, nil when it doesn't.
func (c *Client) fileURL(f SharedFile) *url.URL {
	for _, raw := range []string{f.URLPrivateDownload, f.URLPrivate} {
		if raw == "" {
			continue
		}
		if u, err := url.Parse(raw); err == nil && c.servesFiles(u) {
			return u
		}
	}
	return nil
}

// Download opens f's content (files:read), which the caller closes; ctx bounds
// the whole transfer.
func (c *Client) Download(ctx context.Context, f SharedFile) (io.ReadCloser, error) {
	u := c.fileURL(f)
	if u == nil {
		return nil, errNotTheFile
	}
	if limit := c.pausedFor(methodFile); limit != nil {
		return nil, limit
	}
	token, err := c.bearer(ctx, SecretBotToken, false)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	client := *c.http
	client.Timeout = 0
	client.CheckRedirect = c.followFile(token)
	res, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	ctype := mediaTypeOf(res.Header.Get("Content-Type"))
	switch {
	case res.StatusCode == http.StatusTooManyRequests:
		err = c.limited(methodFile, res.Header)
	case res.StatusCode >= 300 && res.StatusCode < 400, res.StatusCode == http.StatusUnauthorized, res.StatusCode == http.StatusForbidden:
		err = errNotTheFile
	case res.StatusCode != http.StatusOK:
		err = &StatusError{Method: methodFile, Status: res.StatusCode}
	case ctype == "text/html" && !maybePage(f.Mimetype):
		err = errNotTheFile
	}
	if err != nil {
		res.Body.Close()
		return nil, err
	}
	return res.Body, nil
}

// maybePage reports whether a file of type mimetype may be a web page itself:
// text, or a post or canvas of Slack's own, which it serves as one.
func maybePage(mimetype string) bool {
	return mimetype == "" || strings.HasPrefix(mimetype, "text/") || strings.HasPrefix(mimetype, "application/vnd.slack")
}

// mediaTypeOf is a Content-Type's media type without its parameters, "" for
// one that can't be read.
func mediaTypeOf(ctype string) string {
	mt, _, err := mime.ParseMediaType(ctype)
	if err != nil {
		return ""
	}
	return mt
}

// limited pauses method for as long as a 429's headers say.
func (c *Client) limited(method string, h http.Header) *RateLimitError {
	wait := time.Minute
	if secs, err := strconv.Atoi(strings.TrimSpace(h.Get("Retry-After"))); err == nil && secs > 0 {
		wait = time.Duration(secs) * time.Second
	}
	until := c.now().Add(wait)
	c.pause(method, until)
	return &RateLimitError{Method: method, Until: until}
}

// deniedTTL bounds how long an agent is told that the app lacks FilesReadScope
// without Slack being asked again (issue #1814): an agent that is told so
// doesn't try, and sends the person to add a scope they may just have added. It
// is less than it takes to add the scope, reinstall the app and attach a file
// again. An app that does lack the scope costs at most one call in this time,
// however many messages with files arrive, and one that has it costs none.
const deniedTTL = 10 * time.Second

// lacksFiles reports whether the app's token is known to lack FilesReadScope.
// That it has the scope is taken from what Slack last said, and that it lacks
// it only from an answer less than ttl old, or the last one when Slack can't
// say now. A token Slack reports no scopes for may have it.
func (c *Client) lacksFiles(ctx context.Context, ttl time.Duration) bool {
	return deniesFiles(c.identity(ctx)) && deniesFiles(c.identityWithin(ctx, ttl))
}

func deniesFiles(id Identity) bool { return id.Scopes != nil && !id.Grants(FilesReadScope) }

// unread is why a file can't be read: a refusal's code, and the words for
// the agent.
type unread struct{ code, why string }

const noFilesScope = "the Slack app lacks the " + FilesReadScope + " scope, which whoever runs it adds by reinstalling the app"

// whyUnread is why f can't be read, nil when it can. lacks is that the token
// lacks FilesReadScope.
func (t *Tools) whyUnread(c *Client, f SharedFile, lacks bool) *unread {
	switch limit := t.maxDownload(); {
	case f.Mode == modeDeleted:
		return &unread{"file_deleted", "it was deleted"}
	case f.Access == accessNotFound:
		return &unread{"file_not_found", "Slack no longer has it, or the app can't see it: it may have been deleted"}
	case f.Mode == modeHidden:
		return &unread{"file_hidden", "Slack hides it, as it is older than the workspace's plan shows"}
	case f.IsExternal || f.Mode == modeExternal:
		return &unread{"file_not_in_slack", "it is kept outside Slack" + linkOf(f.URLPrivate)}
	case lacks:
		return &unread{"files_scope_missing", noFilesScope}
	case f.Size > limit:
		return &unread{"too_large", tooLarge(f.Size, limit)}
	case c.fileURL(f) == nil:
		return &unread{"file_not_served", "Slack gives no download for this kind of file"}
	}
	return nil
}

// linkOf is ", at <raw>" for a web link, else "".
func linkOf(raw string) string {
	if u, err := url.Parse(raw); err != nil || u.Host == "" || u.Scheme != "https" && u.Scheme != "http" {
		return ""
	}
	return ", at " + raw
}

func tooLarge(size, limit int64) string {
	return fmt.Sprintf("it is %.1f MiB, and a file of up to %d MiB can be read", float64(size)/(1<<20), limit>>20)
}

// maxDownload is the largest file slack.file hands back: a host that holds no
// files for calls takes it inline, in one protocol message.
func (t *Tools) maxDownload() int64 {
	if t.o.Artifacts == nil {
		return min(MaxDownload, protocol.MaxOperationFileBytes)
	}
	return MaxDownload
}

// FileView is a message's file as slack.thread presents it: Read is the call
// that saves it, or Unreadable why nothing can.
type FileView struct {
	ID         string `json:"id"`
	Name       string `json:"name,omitempty"`
	Type       string `json:"type,omitempty"`
	Size       int64  `json:"size,omitempty"`
	Read       string `json:"read,omitempty"`
	Unreadable string `json:"unreadable,omitempty"`
}

// fileViews are the files m carries. lacks is as for whyUnread, asked only of
// a message with files.
func (t *Tools) fileViews(b *bound, m Message, lacks func() bool) []FileView {
	var out []FileView
	for _, f := range m.Files {
		v := FileView{ID: f.ID, Name: f.Name, Type: f.Mimetype, Size: f.Size}
		switch u := t.whyUnread(b.src.Client, f, lacks()); {
		case u != nil:
			v.Unreadable = u.why
		case !slices.Contains(b.a.Operations, OpFile):
			v.Unreadable = "you aren't granted " + OpFile + ", which reads it"
		default:
			v.Read = fileCall(b.thread, f.ID)
		}
		out = append(out, v)
	}
	return out
}

// fileCall is the call that saves a thread's file. It names the thread, as
// replyCall does.
func fileCall(thread, id string) string {
	return fmt.Sprintf("call %s {\"thread_ts\": %q, \"file_id\": %q, \"save_to\": …}", OpFile, thread, id)
}

// fileInput is slack.file's input. The ID can't be called file: that names a
// file the caller sent (extension.FileField).
type fileInput struct {
	ThreadTS string `json:"thread_ts,omitempty" doc:"the thread the file is in, of those this Work holds; default the thread of the message that led to this turn, or the latest this Work posted when none did"`
	FileID   string `json:"file_id" doc:"the file's ID (F…), as slack.thread and the message it came with give it"`
	SaveTo   string `json:"save_to,omitempty" doc:"the path the os client saves the file to; without it the file isn't saved"`
}

func (t *Tools) file(ctx context.Context, b *bound, data json.RawMessage) (any, error) {
	var in fileInput
	if err := decode(data, &in); err != nil {
		return nil, err
	}
	if in.FileID == "" {
		return nil, refuse("missing_field", "file_id is required: the ID (F…) %s gives the file", OpThread)
	}
	if err := b.at(in.ThreadTS); err != nil {
		return nil, err
	}
	c := b.src.Client
	messages, _, err := c.Thread(ctx, b.channel, b.thread, "", "")
	if err != nil {
		return nil, err
	}
	f, ok := fileIn(messages, in.FileID)
	if !ok {
		return nil, refuse("file_not_in_thread", "no message in thread %s carries file %.40q: %s lists the files of a thread this Work holds", b.thread, in.FileID, OpThread)
	}
	if u := t.whyUnread(c, f, c.lacksFiles(ctx, 0)); u != nil {
		return nil, refuse(u.code, "nothing was saved: %s", u.why)
	}
	limited, cancel := context.WithTimeout(ctx, downloadTimeout)
	defer cancel()
	out, err := t.download(limited, c, f, in.SaveTo)
	var status *StatusError
	switch {
	case err != nil && ctx.Err() == nil && limited.Err() != nil:
		return nil, refuse("slack_unavailable", "nothing was saved: Slack took more than %d seconds to send the file; try again", int(downloadTimeout.Seconds()))
	case errors.Is(err, errNotTheFile):
		return nil, refuse("file_refused", "nothing was saved: Slack wouldn't give the app the file, as when it lacks the %s scope or may not see the file", FilesReadScope)
	case errors.As(err, &status) && status.Status < 500:
		return nil, refuse("file_refused", "nothing was saved: Slack wouldn't give the app the file (http %d)", status.Status)
	}
	return out, err
}

// fileIn is the file with id that one of a thread's messages carries. Messages
// that aren't conversation, which slack.thread leaves out, carry none.
func fileIn(messages []Message, id string) (SharedFile, bool) {
	for _, m := range messages {
		if !observed[m.Subtype] {
			continue
		}
		if i := slices.IndexFunc(m.Files, func(f SharedFile) bool { return f.ID == id }); i >= 0 {
			return m.Files[i], true
		}
	}
	return SharedFile{}, false
}

// download hands f's content back as a file (extension.FileSchema), which the
// os client saves to saveTo: streamed to the host's artifact store or, without
// one, inline.
func (t *Tools) download(ctx context.Context, c *Client, f SharedFile, saveTo string) (any, error) {
	body, err := c.Download(ctx, f)
	if err != nil {
		return nil, err
	}
	defer body.Close()
	ctype, limit := f.Mimetype, t.maxDownload()
	if ctype == "" {
		ctype = "application/octet-stream"
	}
	name := uploadName(f.Name)
	out := map[string]any{"name": name, "content_type": ctype, "save_to": saveTo}
	// What Slack says of a file's size isn't what bounds it.
	content := io.LimitReader(body, limit+1)
	over := func(n int64) error {
		if n <= limit {
			return nil
		}
		return refuse("too_large", "nothing was saved: it is over %d MiB, the most that can be read", limit>>20)
	}
	if t.o.Artifacts == nil {
		held, err := io.ReadAll(content)
		if err == nil {
			err = over(int64(len(held)))
		}
		if err != nil {
			return nil, err
		}
		out["size"], out["base64"] = len(held), base64.StdEncoding.EncodeToString(held)
	} else {
		w, err := t.o.Artifacts.Create(ctx, ctype)
		if err != nil {
			return nil, err
		}
		n, err := io.Copy(w, content)
		if err == nil {
			err = over(n)
		}
		if err != nil {
			_ = w.Close()
			return nil, err
		}
		ref, err := w.Commit(ctx)
		if err != nil {
			return nil, err
		}
		out["size"], out[extension.FileField] = n, extension.FileOf(ref, name)
	}
	data, err := json.Marshal(out)
	return domain.Payload{Schema: extension.FileSchema, Data: data}, err
}
