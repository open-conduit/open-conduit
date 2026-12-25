package branches

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// Service is the outside system: a toy database service whose branches are files
// in a directory. Like many real ones it takes no idempotency key, so each call
// to create makes another branch, and what it offers instead is a search by tag.
type Service struct{ Dir string }

// Branch is one it has made.
type Branch struct {
	Name     string `json:"name"`
	Tag      string `json:"tag"`
	Kind     string `json:"kind"`
	Password string `json:"password"`
}

// Faults a test can have the service meet (SetFault).
const (
	// FaultLose makes the next branch and drops the answer.
	FaultLose = "lose"
	// FaultKill makes the next branch and kills the host before it hears.
	FaultKill = "kill"
	// FaultSlow holds a call to create until the fault is cleared.
	FaultSlow = "slow"
	// FaultDown answers nothing until the fault is cleared.
	FaultDown = "down"
	// FaultFull refuses to create until the fault is cleared.
	FaultFull = "full"
)

var (
	errDown = errors.New("the database service doesn't answer")
	errFull = errors.New("the project has all the branches its plan allows")
)

// SetFault has the service meet a fault, "" for none.
func (s Service) SetFault(fault string) error {
	path := filepath.Join(s.Dir, "fault")
	if fault == "" {
		if err := os.Remove(path); !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	return os.WriteFile(path, []byte(fault), 0o600)
}

func (s Service) fault() string {
	raw, _ := os.ReadFile(filepath.Join(s.Dir, "fault"))
	return strings.TrimSpace(string(raw))
}

// List is every branch there is.
func (s Service) List() ([]Branch, error) {
	if s.fault() == FaultDown {
		return nil, errDown
	}
	return s.list()
}

func (s Service) list() ([]Branch, error) {
	paths, err := filepath.Glob(filepath.Join(s.Dir, "br-*.json"))
	if err != nil {
		return nil, err
	}
	var out []Branch
	for _, path := range paths {
		raw, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		var b Branch
		if err == nil {
			err = json.Unmarshal(raw, &b)
		}
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, nil
}

// Count is how many branches there are, whatever the service answers.
func (s Service) Count() (int, error) {
	all, err := s.list()
	return len(all), err
}

// Create makes a branch, another each time it is called.
func (s Service) Create(tag, kind string) (Branch, error) {
	for s.fault() == FaultSlow {
		time.Sleep(10 * time.Millisecond)
	}
	fault := s.fault()
	switch fault {
	case FaultDown:
		return Branch{}, errDown
	case FaultFull:
		return Branch{}, errFull
	}
	b := Branch{Name: "br-" + strings.ToLower(rand.Text()[:10]), Tag: tag, Kind: kind, Password: rand.Text()}
	raw, err := json.Marshal(b)
	if err != nil {
		return Branch{}, err
	}
	path := filepath.Join(s.Dir, b.Name+".json")
	if err = os.WriteFile(path+".tmp", raw, 0o600); err == nil {
		err = os.Rename(path+".tmp", path)
	}
	if err != nil {
		return Branch{}, err
	}
	switch fault {
	case FaultLose:
		return Branch{}, errors.Join(errDown, s.SetFault(""))
	case FaultKill:
		_ = s.SetFault("")
		_ = syscall.Kill(os.Getppid(), syscall.SIGKILL)
		select {} // killed with the host, before it can answer
	}
	return b, nil
}

// Delete removes a branch, and is done when there is none of that name.
func (s Service) Delete(name string) error {
	if s.fault() == FaultDown {
		return errDown
	}
	if err := os.Remove(filepath.Join(s.Dir, name+".json")); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
