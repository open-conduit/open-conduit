package extension

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"time"

	"github.com/open-conduit/open-conduit/domain"
)

// AccountExecutor is optional, for an executor whose runs sign in to
// something that limits what each account may use (a plan's usage limit, an
// API key's quota). Account says which account a binding's runs sign in with,
// so the host can hold only the Work that shares an account at its limit
// (Result.Limit), tell when that account's credential was replaced, offer the
// bindings on another, and keep how much of its plan is used (Result.Plan).
//
// The host asks before a launch, again while Work is held, and when somebody
// asks how much of a plan is used, with the secrets a launch would get. Account starts nothing, calls no model and
// changes nothing. ErrNoAccount means the executor can't tell: the binding's
// runs are then never held for another's limit.
type AccountExecutor interface {
	Account(context.Context, AccountRequest) (Account, error)
}

// ErrNoAccount is Account's answer for a binding whose account can't be told.
var ErrNoAccount = errors.New("the binding's account can't be told")

// AccountRequest is a binding as a launch of it for Work would be given.
type AccountRequest struct {
	Work    domain.Work
	Config  domain.Payload
	Secrets map[string]string
	HostEnv map[string]string
	// Container says the runs are in a container, where the host's own logins
	// aren't, so only what the binding selects signs them in.
	Container bool
	// Key is the host's key for this executor's account IDs (ID). It is not
	// a credential, and is kept nowhere but the host.
	Key []byte
}

// ID makes an account's ID of what tells it from any other: its credential,
// or the account a login names, and the endpoint it is for. The parts can't be
// read back from it, or checked against a guess without the host's key, so a
// credential may be one of them.
func (r AccountRequest) ID(parts ...string) string {
	mac := hmac.New(sha256.New, r.Key)
	var n [8]byte
	for _, p := range parts {
		binary.BigEndian.PutUint64(n[:], uint64(len(p)))
		mac.Write(n[:])
		mac.Write([]byte(p))
	}
	return hex.EncodeToString(mac.Sum(nil)[:16])
}

// Account is what a binding's runs sign in with.
type Account struct {
	// ID tells the account from the executor's others (AccountRequest.ID).
	// It changes when the credential is replaced by another account's, and is
	// never a credential, part of one or a plain hash of one.
	ID string `json:"id"`
	// Name is what a person would know it by: the secret's name, or "Claude
	// login". It is shown, so it is never a value.
	Name string `json:"name,omitempty"`
	// Agent is what a sentence calls the agent that signs in ("Claude
	// Code"); the executor's name when empty.
	Agent string `json:"agent,omitempty"`
	// Class is the part of the account's use the runs count towards, where
	// the account limits some separately (a model family); "" when it is not
	// known. A limit on a class (UsageLimit.Class) holds only its own runs.
	Class string `json:"class,omitempty"`
}

// MaxAccountField bounds each of an Account's fields.
const MaxAccountField = 200

// Valid reports whether the account may be recorded and shown.
func (a Account) Valid() bool {
	for _, s := range []string{a.ID, a.Name, a.Agent, a.Class} {
		if !shownText(s) {
			return false
		}
	}
	return a.ID != ""
}

func plainText(s string) bool {
	for _, r := range s {
		if r < ' ' || r == 0x7f || r == '�' {
			return false
		}
	}
	return true
}

// UsageLimit says a turn stopped because the account it signed in with is at
// its usage limit (Result.Limit).
type UsageLimit struct {
	// ResetsAt is when the provider says the limit lifts, nil when it
	// doesn't say.
	ResetsAt *time.Time `json:"resets_at,omitempty"`
	// Class is the only use the limit is on (Account.Class), "" for all of
	// the account's.
	Class string `json:"class,omitempty"`
}
