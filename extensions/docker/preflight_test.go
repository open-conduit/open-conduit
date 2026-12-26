package docker

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/extension"
)

// TestPreflightLeftoversAreSwept (#1180): what a preflight makes is labelled
// as this host's, with when it was made, and the next preflight removes what
// one cut short left, gateway before network. One that may still be running,
// and another host's, are left alone.
func TestPreflightLeftoversAreSwept(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	old, fresh := strconv.FormatInt(now.Add(-time.Hour).Unix(), 10), strconv.FormatInt(now.Add(-time.Minute).Unix(), 10)
	dir := t.TempDir()
	script := `d=` + dir + `
echo "$*" >> "$d/calls"
case "$3 $4" in
"ps "*) printf 'gw-old|` + old + `\ngw-fresh|` + fresh + `\ngw-odd|\n';;
"network ls") printf 'net-old\nnet-fresh\nnet-other\n';;
"network inspect") case "$*" in
  *IPAM*) echo 'false|172.30.0.0/16 172.30.0.1;';;
  *) echo '"net-old" {"dev.open-conduit.host":"host-1","dev.open-conduit.preflight":"` + old + `"}'
     echo '"net-fresh" {"dev.open-conduit.host":"host-1","dev.open-conduit.preflight":"` + fresh + `"}'
     echo '"net-other" {"dev.open-conduit.host":"host-2","dev.open-conduit.preflight":"` + old + `"}';;
  esac;;
esac`
	bin := filepath.Join(dir, "docker")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"+script+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	p := New(Options{Docker: bin, Host: "host-1", Gateway: testGateway, Now: func() time.Time { return now }, Environ: func() []string { return []string{"PATH=" + os.Getenv("PATH")} }})
	if code, err := p.Preflight(context.Background(), "default"); err != nil {
		t.Fatalf("%s: %v", code, err)
	}
	raw, _ := os.ReadFile(filepath.Join(dir, "calls"))
	calls := strings.Split(strings.TrimSpace(string(raw)), "\n")
	at := func(parts ...string) int {
		for i, c := range calls {
			ok := true
			for _, p := range parts {
				ok = ok && strings.Contains(c, p)
			}
			if ok {
				return i
			}
		}
		return -1
	}
	host, stamp := extension.ContainerLabelHost+"=host-1", "dev.open-conduit.preflight="+strconv.FormatInt(now.Unix(), 10)
	if at("network create", host, stamp) < 0 {
		t.Errorf("the network isn't labelled:\n%s", raw)
	}
	if at(" run -d ", "-gw", host, stamp) < 0 {
		t.Errorf("the gateway isn't labelled:\n%s", raw)
	}
	if gw, net := at("rm --force --volumes gw-old"), at("network rm net-old"); gw < 0 || net < gw {
		t.Errorf("the leftovers weren't removed, the gateway first:\n%s", raw)
	}
	if at("rm --force --volumes oc-preflight-", "-gw") < 0 {
		t.Errorf("the preflight's own gateway wasn't removed with its volumes:\n%s", raw)
	}
	for _, kept := range []string{"rm --force --volumes gw-fresh", "rm --force --volumes gw-odd", "network rm net-fresh", "network rm net-other"} {
		if at(kept) >= 0 {
			t.Errorf("ran %q:\n%s", kept, raw)
		}
	}
}
