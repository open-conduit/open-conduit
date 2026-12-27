package management

import (
	"context"
	"time"
)

// BackupControl takes a backup bundle on request and says what became of one.
type BackupControl interface {
	// RequestBackup starts a backup, or joins the one under way (joined).
	RequestBackup(ctx context.Context) (b Backup, joined bool, err error)
	// Backup is a bundle's state, false when the daemon doesn't know it.
	Backup(ctx context.Context, bundle string) (Backup, bool, error)
}

// ErrBackupsOff refuses a backup from a daemon that takes none.
var ErrBackupsOff = fail(409, "backups_off", "this daemon takes no backups: it runs with --backup-interval 0")

// A bundle's states.
const (
	// BackupTaking: the bundle is being made.
	BackupTaking = "taking"
	// BackupShipping: it is made, and on its way to the destinations.
	BackupShipping = "shipping"
	// BackupLanded: every configured destination holds it.
	BackupLanded = "landed"
	// BackupPublished: it is in the daemon's backup directory, and no
	// destination is configured.
	BackupPublished = "published"
	// BackupFailed: it couldn't be made, or couldn't be read back
	// (backup_unreadable), so it wasn't kept; Problem is a safe code.
	BackupFailed = "failed"
	// BackupShipFailed: a destination didn't take it. It is tried again at
	// RetryAt, so it may still land.
	BackupShipFailed = "ship_failed"
	// BackupSuperseded: SupersededBy was made before it landed, and is
	// shipped in its place.
	BackupSuperseded = "superseded"
)

// Backup is POST /backups' and GET /backups/{bundle}'s answer: a bundle and
// how far it has got.
type Backup struct {
	Bundle string `json:"bundle"`
	State  string `json:"state"`
	// Destinations are the outcomes of the latest attempt to ship it, empty
	// until one ends.
	Destinations []BackupDestination `json:"destinations"`
	Problem      string              `json:"problem,omitempty"`
	RetryAt      *time.Time          `json:"retry_at,omitempty"`
	SupersededBy string              `json:"superseded_by,omitempty"`
}

// BackupDestination is whether a destination holds the bundle, and what went
// wrong when it doesn't.
type BackupDestination struct {
	Name    string `json:"name"`
	Landed  bool   `json:"landed"`
	Problem string `json:"problem,omitempty"`
}

func (s *Server) backupControl() (BackupControl, error) {
	if s.o.Backups == nil {
		return nil, fail(503, "unavailable", "this server doesn't take backups")
	}
	return s.o.Backups, nil
}

// requestBackup is POST /backups: take a bundle as the schedule does and ship
// it. It answers at once with the bundle's name, to ask about with
// GET /backups/{bundle}.
func (s *Server) requestBackup(c *call, in *noBody) (int, *Backup, error) {
	if err := c.decode(); err != nil {
		return 0, nil, err
	}
	b, err := s.backupControl()
	if err != nil {
		return 0, nil, err
	}
	out, joined, err := b.RequestBackup(c.ctx)
	if err != nil {
		return 0, nil, err
	}
	c.note("bundle", out.Bundle)
	if joined {
		c.note("outcome", "joined")
	}
	return 202, &out, nil
}

func (s *Server) getBackup(c *call) (int, *Backup, error) {
	if err := noQuery(c); err != nil {
		return 0, nil, err
	}
	b, err := s.backupControl()
	if err != nil {
		return 0, nil, err
	}
	out, ok, err := b.Backup(c.ctx, c.params[0])
	if err != nil {
		return 0, nil, err
	}
	if !ok {
		return 0, nil, fail(404, "not_found", "the daemon knows no bundle of that name; if it restarted while taking it, ask for another")
	}
	return 200, &out, nil
}
