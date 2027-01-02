package extension

import "strings"

// ConfigReference is a name an entry's config uses for something the host
// knows and the entry's own extension doesn't: a toolbelt operation or a
// kind of Work another extension registers. The extension says where its
// config names one, and the host, which has every registration, checks it.
// Set one of Operation and WorkKind, each an exact name or a prefix ending
// in ".*" (MatchName).
type ConfigReference struct {
	Operation string `json:"operation,omitempty"`
	WorkKind  string `json:"work_kind,omitempty"`
	// Path is the JSON pointer of the name within the entry's config
	// (ConfigPointer).
	Path string `json:"path,omitempty"`
}

// NamePrefix reports whether pattern is a prefix ending in ".*", which
// stands for every name under it, rather than one exact name.
func NamePrefix(pattern string) bool { return strings.HasSuffix(pattern, ".*") }

// MatchName reports whether name is pattern, or is under a pattern ending in
// ".*" ("deploy.*" matches deploy.run, and not deploy).
func MatchName(pattern, name string) bool {
	return pattern == name || NamePrefix(pattern) && strings.HasPrefix(name, strings.TrimSuffix(pattern, "*"))
}
