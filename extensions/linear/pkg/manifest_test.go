package linearext

import "testing"

// The host refuses a package whose manifest isn't valid, such as one with a
// field's help over protocol.MaxFieldHelp.
func TestManifestIsValid(t *testing.T) {
	if err := Manifest().Validate(); err != nil {
		t.Fatal(err)
	}
}
