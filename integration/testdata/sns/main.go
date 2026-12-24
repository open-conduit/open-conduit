// Command sns-extension is the first-party sns package with its requests to
// SNS sent to OC_TEST_SNS, a fake the test serves, in place of AWS's hosts.
// Each keeps the URL it was for in X-Test-Url. Everything else, the check of
// which hosts it may ask included, is the package's own.
package main

import (
	"net/http"
	"net/url"
	"os"

	"github.com/open-conduit/open-conduit/extensions/sns"
	"github.com/open-conduit/open-conduit/protocol/sdk"
)

type toFake struct{ at *url.URL }

func (f toFake) RoundTrip(r *http.Request) (*http.Response, error) {
	out := r.Clone(r.Context())
	out.Header.Set("X-Test-Url", r.URL.String())
	out.URL, out.Host = f.at, f.at.Host
	return http.DefaultTransport.RoundTrip(out)
}

func main() {
	at, err := url.Parse(os.Getenv("OC_TEST_SNS"))
	if err != nil || at.Host == "" {
		os.Exit(1)
	}
	ext := sns.Build(sns.Options{Transport: toFake{at}})
	ext.Manifest.Command = []string{"sns-extension"}
	_ = sdk.Serve(ext)
}
