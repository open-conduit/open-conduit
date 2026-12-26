package extension_test

import (
	"flag"
	"reflect"
	"testing"

	"github.com/open-conduit/open-conduit/extension"
)

// A setup's flags come from the FlagSet that parses them, in its synopsis's
// order, so none can be left out of its help: one the synopsis doesn't name
// comes last.
func TestSetupFlags(t *testing.T) {
	fs := flag.NewFlagSet("init acme", flag.ContinueOnError)
	fs.String("api-url", "", "call the API at `URL`")
	fs.Bool("holds", false, "hold issues")
	fs.String("repo", "", "work the issues of `OWNER/NAME`")
	fs.String("repo-token", "", "where to read the token: a `REF`")
	fs.String("start", "all", "`WHICH` issues to start on")
	got := extension.SetupFlags(fs, "--repo-token REF [--repo OWNER/NAME] [--start all|new | --holds]")
	want := []extension.SetupFlag{
		{Name: "repo-token", Value: "REF", Summary: "where to read the token: a REF"},
		{Name: "repo", Value: "OWNER/NAME", Summary: "work the issues of OWNER/NAME"},
		{Name: "start", Value: "WHICH", Summary: "WHICH issues to start on (default all)"},
		{Name: "holds", Summary: "hold issues"},
		{Name: "api-url", Value: "URL", Summary: "call the API at URL"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got  %+v\nwant %+v", got, want)
	}
}
