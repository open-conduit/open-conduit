package storage

import (
	"context"
	"strings"
	"testing"
)

type nullArchiveBackend struct{}

func (nullArchiveBackend) Open(context.Context, string) (EventArchive, error) { return nil, ErrInvalid }

// A registered archive backend is found by name, an unknown name lists the
// ones built in, and a second registration under a name panics.
func TestEventArchiveRegistry(t *testing.T) {
	RegisterEventArchiveBackend("registry-test", nullArchiveBackend{})
	if b, err := LookupEventArchiveBackend("registry-test"); err != nil || b == nil {
		t.Fatalf("lookup: %v, %v", b, err)
	}
	if _, err := LookupEventArchiveBackend("absent"); err == nil || !strings.Contains(err.Error(), "registry-test") {
		t.Fatalf("unknown name: %v", err)
	}
	for _, register := range []func(){
		func() { RegisterEventArchiveBackend("registry-test", nullArchiveBackend{}) },
		func() { RegisterEventArchiveBackend("", nullArchiveBackend{}) },
		func() { RegisterEventArchiveBackend("registry-nil", nil) },
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Fatal("registration didn't panic")
				}
			}()
			register()
		}()
	}
}
