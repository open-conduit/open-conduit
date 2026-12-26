package client

import (
	"encoding/json"
	"reflect"
	"testing"
)

// <, > and & read as themselves, and nothing else about the JSON changes: a
// large number, an object's order, another escape, or text that only looks
// like one of these.
func TestPlainJSON(t *testing.T) {
	for in, want := range map[string]string{
		`{"a":"\u003cb\u003e \u0026amp;"}`:              `{"a":"<b> &amp;"}`,
		`{"a":"\u003C\u003E"}`:                          `{"a":"<>"}`,
		`{"\u003ckey\u003e":1}`:                         `{"<key>":1}`,
		`{"z":12345678901234567890,"a":1.10,"n":1e400}`: `{"z":12345678901234567890,"a":1.10,"n":1e400}`,
		`{"z":"\u003c","a":12345678901234567890}`:       `{"z":"<","a":12345678901234567890}`,
		`"\\u003c"`:                              `"\\u003c"`,
		`"\\\u003c"`:                             `"\\<"`,
		`"\\\\u003c"`:                            `"\\\\u003c"`,
		`"\"\u003c\"\n\u2028\u0022\u001b\u00e9"`: `"\"<\"\n\u2028\u0022\u001b\u00e9"`,
		`"<>&"`:                                  `"<>&"`,
		``:                                       ``,
		// Not JSON, which it leaves as it finds.
		`\`:      `\`,
		`"\u003`: `"\u003`,
	} {
		b := []byte(in)
		if got := string(PlainJSON(b)); got != want {
			t.Errorf("%s reads %s, want %s", in, got, want)
		}
		if string(b) != in {
			t.Errorf("%s was changed in place to %s", in, b)
		}
	}
}

// The text is the same JSON value, whatever it has in it.
func TestPlainJSONIsTheSameValue(t *testing.T) {
	want := map[string]any{}
	for r := rune(0); r < 0x3000; r++ {
		want[string(r)+`\u003c\<`] = `\` + string(r) + `\\u0026&`
	}
	b, err := json.MarshalIndent(want, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	plain := PlainJSON(b)
	if len(plain) >= len(b) {
		t.Fatalf("%d bytes became %d", len(b), len(plain))
	}
	var got map[string]any
	if err := json.Unmarshal(plain, &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatal("the value changed")
	}
}
