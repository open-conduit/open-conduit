package slack

import (
	"context"
	"strings"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

var _ extension.WorkEraser = (*Extension)(nil)

// EraseWork takes what was said out of the records of the Work's messages:
// its replies, its files, the messages that carried its requests to people
// and those that showed its progress. Each keeps where it is in Slack, so
// nothing is posted twice; one that wasn't posted never will be.
func (x *Extension) EraseWork(ctx context.Context, e extension.WorkErasure) ([]domain.CorrelationKey, error) {
	if x.h.Store == nil {
		return nil, nil
	}
	var configured []string
	for _, s := range x.list() {
		configured = append(configured, s.settings.get().Namespace)
	}
	for _, source := range e.Sources(configured...) {
		if err := x.eraseRecords(ctx, projectionNamespace(source), e.Work); err != nil {
			return nil, err
		}
	}
	return nil, nil
}

func (x *Extension) eraseRecords(ctx context.Context, ns string, work domain.ID) error {
	if err := storage.EditJSON(ctx, x.h.Store, x.now, ns, "intent/", func(_ string, r *intentRecord) bool {
		return r.Work == work && !r.Erased && r.erase()
	}); err != nil {
		return err
	}
	if err := storage.EditJSON(ctx, x.h.Store, x.now, ns, "upload/", func(_ string, r *uploadRecord) bool {
		return r.Work == work && !r.Erased && r.erase()
	}); err != nil {
		return err
	}
	if err := storage.EditJSON(ctx, x.h.Store, x.now, ns, "dm/", func(_ string, r *requestMessage) bool {
		return r.Work == work && !r.Erased && r.erase()
	}); err != nil {
		return err
	}
	return storage.EditJSON(ctx, x.h.Store, x.now, ns, "progress/", func(_ string, r *progressRecord) bool {
		return r.Work == work && !r.Erased && r.erase()
	})
}

// projectionNamespace holds the records of the entry with that namespace.
func projectionNamespace(namespace string) string {
	return "slack.projection." + digest(namespace)[:16]
}

func (r *intentRecord) erase() bool {
	r.Erased, r.Text, r.TextDigest, r.Content, r.BlocksDigest, r.Detail = true, "", "", nil, "", ""
	r.Refused.erase()
	if r.State != IntentPosted {
		r.State = IntentFailed
	}
	// A prompt is closed by posting its words again without the buttons, and
	// answered by a reply that fits its choices.
	r.Shown, r.Replies, r.Closed = nil, nil, r.Closed || r.Asks != nil
	return true
}

func (r *uploadRecord) erase() bool {
	r.Erased, r.Name, r.Title, r.Digest = true, "", "", ""
	r.Refused.erase()
	if r.State != IntentPosted {
		r.State = IntentFailed
	}
	return true
}

func (r *requestMessage) erase() bool {
	r.Erased, r.ID, r.User, r.Title, r.Shown, r.Link = true, strings.TrimSuffix(r.ID, r.User), "", "", nil, ""
	r.Refused.erase()
	switch r.State {
	case messagePosted, messageAttempted:
		r.State = messageClosed
	case messagePending:
		r.State = messageFailed
	}
	return true
}

func (r *progressRecord) erase() bool {
	r.Erased, r.Steps, r.Digest = true, nil, ""
	r.Refused.erase()
	return true
}

func (r *slackRefusal) erase() {
	if r != nil {
		r.Detail, r.Digest = "", ""
	}
}
