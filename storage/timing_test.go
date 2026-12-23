package storage

import (
	"context"
	"testing"
)

func TestCallerNameSkipsStoresAndWrappers(t *testing.T) {
	const module = "github.com/open-conduit/open-conduit/"
	for _, c := range []struct{ function, want string }{
		{module + "internal/runtime.(*Scheduler).ArchiveEvents", "runtime.Scheduler.ArchiveEvents"},
		{module + "internal/runtime.(*Scheduler).Hold.func1", "runtime.Scheduler.Hold"},
		{module + "internal/runtime.(*Scheduler).Hold.func1.2", "runtime.Scheduler.Hold"},
		{module + "internal/management.BootstrapOperator", "management.BootstrapOperator"},
		{module + "internal/runtime.(*Scheduler).transact", ""},
		{module + "internal/runtime.(*instrumentedStore).Transact", ""},
		{module + "internal/runtime.(*instrumentedStore).Transact.func1", ""},
		{module + "storage.RetryPolicy.run", ""},
		{module + "internal/storage/sqlite.(*Store).run", ""},
		{"runtime.goexit", ""},
	} {
		got, ok := callerName(c.function)
		if got != c.want || ok != (c.want != "") {
			t.Errorf("%s: %q %v, want %q", c.function, got, ok, c.want)
		}
	}
}

func TestTransactionNameFromContext(t *testing.T) {
	if got := TransactionName(WithTransactionName(context.Background(), "extension.github")); got != "extension.github" {
		t.Fatalf("name %q", got)
	}
}
