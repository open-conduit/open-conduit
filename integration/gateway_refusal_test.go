package integration_test

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/extensions/modelprovider"
	"github.com/open-conduit/open-conduit/gateway"
)

// TestGatewayRefusalIsNotTheProviders: what the egress gateway answers for a
// model's address it won't connect to is read as its own refusal, naming the
// host, and never as the provider refusing the key. The two agree only on the
// words, so this runs the real gateway.
func TestGatewayRefusalIsNotTheProviders(t *testing.T) {
	g, err := gateway.Start(gateway.Options{Listen: "127.0.0.1:0", Allow: []string{"models.test"}, Log: io.Discard,
		Resolve: func(context.Context, string) ([]net.IP, error) { return []net.IP{net.ParseIP("10.0.0.5")}, nil }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(g.Close)
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true, Proxy: http.ProxyURL(&url.URL{Scheme: "http", Host: g.ProxyAddr()})}}
	for _, host := range []string{"models.test", "unlisted.test"} {
		resp, err := client.Get("http://" + host + "/v1/responses")
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		detail := string(body)
		reason := modelprovider.Classify(resp.StatusCode, "", detail)
		summary, remedy := modelprovider.Explain(reason, detail, "Set the key")
		if reason != modelprovider.Blocked || !strings.Contains(summary, host) || strings.Contains(remedy, "Set the key") {
			t.Errorf("%d %q is %q: %q, %q", resp.StatusCode, detail, reason, summary, remedy)
		}
	}
}
