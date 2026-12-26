package srt

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/open-conduit/open-conduit/extension"
)

// Policy is the operator's policy, the binding's sandbox config. It is
// exactly what a sandboxed process is granted: an executor's or a
// resource's needs are checked against it and never widen it. Paths may
// start with ~ (the home directory) or a placeholder for this attempt's
// paths: {workspace}, {run} or {toolbelt}.
type Policy struct {
	// Write are the paths the process may write (and read). The attempt's
	// own run directory is always writable.
	Write []string `json:"write,omitempty"`
	Read  struct {
		// Deny are paths the process may not read, besides the provider's
		// default denies (credentials, and on Linux the escape sockets).
		// Everything else is readable, as srt reads broadly by default.
		Deny []string `json:"deny,omitempty"`
		// Allow are exceptions beneath Deny; one naming a default deny
		// exactly lifts it.
		Allow []string `json:"allow,omitempty"`
	} `json:"read"`
	Network struct {
		// Allow are the hosts the process may reach, through srt's proxy:
		// a name or *.domain. Everything else is denied.
		Allow []string `json:"allow,omitempty"`
		// Loopback lets the process listen on ports and connect to loopback ones
		// on macOS, for an executor that talks to itself over one. Seatbelt can't
		// tell the process's own ports from the rest, so it can then reach every
		// service that listens on this machine's loopback. On Linux the process
		// always has a loopback, and only its own.
		Loopback bool `json:"loopback,omitempty"`
	} `json:"network"`
	// Sockets are the unix sockets the process may connect to; one the
	// provider hides by default is lifted by listing it.
	Sockets []string `json:"sockets,omitempty"`
	// UnixSockets "all" accepts that on Linux, where seccomp can't allow a
	// unix socket by path, any socket the filesystem policy leaves visible
	// is reachable. Without it a socket on Linux can't be enforced.
	UnixSockets string `json:"unix_sockets,omitempty"`
	// Terminal lets the process open terminals on macOS, for an executor
	// that runs its commands in one. Seatbelt can't tell the process's own from
	// the operator's, so it can then read and write any of theirs that is
	// open. On Linux the process always has terminals, and only its own.
	Terminal bool `json:"terminal,omitempty"`
}

var (
	hostPattern = regexp.MustCompile(`^(\*\.)?([a-z0-9]([a-z0-9-]*[a-z0-9])?\.)*[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)
	errConfig   = errors.New("invalid srt sandbox config")
)

// ParseConfig strictly decodes and checks a binding's sandbox config. Its
// refusal is an *extension.ConfigError naming every field that is wrong.
func ParseConfig(raw json.RawMessage) (Policy, error) {
	var p Policy
	if err := extension.DecodeConfig(raw, &p); err != nil {
		return Policy{}, fmt.Errorf("%w: %w", errConfig, err)
	}
	ce := &extension.ConfigError{}
	for _, l := range []struct {
		pointer string
		paths   []string
	}{{"/write", p.Write}, {"/read/deny", p.Read.Deny}, {"/read/allow", p.Read.Allow}, {"/sockets", p.Sockets}} {
		for i, path := range l.paths {
			if msg := checkPath(path); msg != "" {
				ce.Add(l.pointer+extension.ConfigPointer(i), "invalid_path", msg)
			}
		}
	}
	for i, h := range p.Network.Allow {
		if !hostPattern.MatchString(h) {
			ce.Add(extension.ConfigPointer("network", "allow", i), "invalid_host", "network.allow takes host names or *.domain, without a scheme, port or path")
		}
	}
	if p.UnixSockets != "" && p.UnixSockets != "all" {
		ce.Add("/unix_sockets", "unknown_unix_sockets", "unix_sockets must be all, or left out")
	}
	if err := ce.RefusedAs(errConfig); err != nil {
		return Policy{}, err
	}
	return p, nil
}

// ValidateConfig is ParseConfig for configuration validation.
func ValidateConfig(raw json.RawMessage) error {
	_, err := ParseConfig(raw)
	return err
}

// checkPath says what is wrong with a path of the policy, "" when nothing.
func checkPath(p string) string {
	switch {
	case strings.ContainsRune(p, 0):
		return "strings must not contain NUL"
	case strings.ContainsAny(p, "*?["):
		return "paths are literal; patterns aren't supported"
	case p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, "/"):
		return ""
	}
	for _, ph := range []string{"{workspace}", "{run}", "{toolbelt}"} {
		if p == ph || strings.HasPrefix(p, ph+"/") {
			return ""
		}
	}
	return "a path must be absolute, start with ~/ or start with {workspace}, {run} or {toolbelt}"
}
