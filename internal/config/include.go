package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/open-conduit/open-conduit/extension"
)

// FragmentFile is where an included folder keeps its scopes.
const FragmentFile = ".open-conduit/config.json"

// Includes is what composing a config file's includes needs besides the file.
type Includes struct {
	// Base resolves relative include paths: the config file's directory.
	Base string
	// Previous is the committed generation's normalized document. Its scopes
	// from a folder that has gone stand in for it, disabled.
	Previous json.RawMessage
	// CommittedOnly reads no folder but those Previous has scopes from,
	// for a caller who may not choose what the daemon reads. Any other is
	// refused alike, whether or not it is there.
	CommittedOnly bool
	// Skipped changes what CommittedOnly does with any other: it is left
	// out rather than refused, adding nothing, and its pointer is appended
	// here. What is composed is then not all an apply would compose.
	Skipped *[]string
	// Sourced also takes a stored generation's own document: a scope may
	// carry the source it came from, and stays as given. A submitted include
	// the document gives scopes for has those, and any other keeps
	// Previous's, as with a config file.
	Sourced bool
}

// committed reports whether doc has scopes from folder.
func committed(doc *Document, folder string) bool {
	return doc != nil && slices.ContainsFunc(doc.Scopes, func(sc ScopeConfig) bool { return sc.Source == folder })
}

// FolderConfigurer is optionally implemented by an executor registration
// whose binding config names folders (extension.FolderConfigurer; a
// package's executor declares folder_config). Compose calls it once for each
// binding from an included folder, before validation: it resolves relative
// paths against folder and may default the folder a workspace-free binding
// (one without a resource) runs in. The result is what the generation stores.
type FolderConfigurer = extension.FolderConfigurer

// ValidateFile composes a config file's includes (Compose) and validates the
// result. Diagnostics about an included scope point into its include, as
// includes/<i>/scopes/<j>/...
func ValidateFile(data []byte, reg Registry, inc Includes) (*Snapshot, error) {
	doc, origins, err := compose(data, reg, inc)
	if err != nil {
		return nil, err
	}
	s, err := ValidateDocument(doc, reg)
	var invalidErr *ValidationError
	if errors.As(err, &invalidErr) {
		for i, d := range invalidErr.Diagnostics {
			path := remap(d.Path, origins)
			if inc.Sourced && path != d.Path && strings.HasPrefix(scopeAt(doc, d.Path).Source, SubmittedSource("")) {
				// Whoever removed this scope would look for it in vain.
				invalidErr.Diagnostics[i].Message += "; the document has no scopes for this include, so it keeps the stored ones: give it scopes, or remove the include to drop them"
			}
			if inc.Skipped != nil && len(*inc.Skipped) > 0 && d.Code == "unknown_scope" && strings.HasPrefix(d.Path, "settings/") {
				// The scope may be one of the folder's, which would be fine.
				invalidErr.Diagnostics[i].Message += "; if it is in a folder this config newly includes, that folder isn't read until an admin applies the include, so apply the include first"
			}
			invalidErr.Diagnostics[i].Path = path
		}
		return nil, invalid(invalidErr.Diagnostics, invalidErr.Unasked...)
	}
	return s, err
}

// scopeAt is the composed scope a diagnostic's path is in, the zero scope for
// a path outside them.
func scopeAt(doc *Document, path string) ScopeConfig {
	rest, _ := strings.CutPrefix(path, "scopes/")
	index, _, _ := strings.Cut(rest, "/")
	if k, err := strconv.Atoi(index); err == nil && k >= 0 && k < len(doc.Scopes) {
		return doc.Scopes[k]
	}
	return ScopeConfig{}
}

// Compose parses a config file and replaces its includes with their
// folders' scopes. A folder scope without a parent sits under the include's
// parent; one with a parent names the include's parent or another scope of
// the same folder, so every folder scope is beneath a scope of the file and
// inherits its authorization ceiling, connections and secrets. A folder
// whose config file has gone keeps its scopes from inc.Previous, disabled,
// so deleting it never invalidates the rest of the configuration.
func Compose(data []byte, reg Registry, inc Includes) (*Document, error) {
	doc, _, err := compose(data, reg, inc)
	return doc, err
}

func compose(data []byte, reg Registry, inc Includes) (*Document, []string, error) {
	doc, err := parse(data, true, inc.Sourced)
	if err != nil {
		return nil, nil, err
	}
	origins := make([]string, len(doc.Scopes))
	if len(doc.Includes) == 0 && !inc.Sourced {
		return doc, origins, nil
	}
	var previous *Document
	if len(inc.Previous) > 0 {
		previous, _ = Parse(inc.Previous)
	}
	own, owned := map[string]bool{}, len(doc.Scopes)
	seen, included, names := map[string]bool{}, map[string]bool{}, map[string]bool{}
	given := map[string]bool{} // the sources the document has scopes from
	for _, sc := range doc.Scopes {
		if sc.Source == "" {
			own[sc.ID] = true
		} else {
			included[sc.ID], given[sc.Source] = true, true
		}
	}
	c := &checker{fragment: true}
	var down unasked
	var submitted []ScopeConfig
	var submittedOrigins []string
	for i, in := range doc.Includes {
		p := ptr("includes", i)
		if in.Name != "" {
			// A submitted include's scopes are the committed generation's:
			// only a fragment applied to it changes them.
			if names[in.Name] {
				c.fail(p+"/name", "duplicate_value", "this include is already declared; name each include once")
				continue
			}
			names[in.Name] = true
			if !own[in.Parent] {
				c.fail(p+"/parent", "unknown_scope", "parent must be a scope defined in the config file itself")
			}
			if previous != nil && !given[SubmittedSource(in.Name)] {
				for j, sc := range submittedScopes(previous, in) {
					submitted = append(submitted, sc)
					submittedOrigins = append(submittedOrigins, ptr(p+"/scopes", j))
					included[sc.ID] = true
				}
			}
			continue
		}
		// Refused before the folder is read.
		if reg.Policy.RefusesIncludedFolders() {
			c.fail(p+"/path", PolicyDenied, "the daemon's policy does not allow included folders; use a submitted include or move the scopes into the config file")
			continue
		}
		folder, ok := includeFolder(in.Path, inc.Base)
		if !ok {
			c.fail(p+"/path", "invalid_value", "use an absolute folder, or one relative to the config file's directory")
			continue
		}
		unread := inc.CommittedOnly && !committed(previous, folder)
		if unread && inc.Skipped == nil {
			c.fail(p+"/path", "forbidden", "this folder isn't in the active config; validating a new include needs the admin role")
			continue
		}
		if seen[folder] {
			c.fail(p+"/path", "duplicate_value", "this folder is already included; include it once")
			continue
		}
		seen[folder] = true
		if !own[in.Parent] {
			c.fail(p+"/parent", "unknown_scope", "parent must be a scope defined in the config file itself")
		}
		if unread {
			*inc.Skipped = append(*inc.Skipped, p+"/path")
			continue
		}
		scopes, found := c.folderScopes(folder, p, in.Parent)
		if !found && previous != nil {
			for _, sc := range previous.Scopes {
				if sc.Source == folder {
					sc.Enabled = false
					scopes = append(scopes, sc)
				}
			}
		}
		for j, sc := range scopes {
			origin := ptr(p+"/scopes", j)
			sc.Source = folder
			if found {
				for k, b := range sc.Bindings {
					if b.Disabled {
						continue
					}
					if fc, ok := reg.Executors[b.Executor].(FolderConfigurer); ok {
						config, err := fc.FolderConfig(b.Config, folder, b.Resource != nil)
						if err != nil {
							down.note(err)
							for _, d := range Owned(ptr(origin+"/bindings", k)+"/config", err, fmt.Sprintf("executor %s rejected this binding config; correct it against the executor's documented config", b.Executor)) {
								c.fail(d.Path, d.Code, d.Message)
							}
							continue
						}
						sc.Bindings[k].Config = canonical(json.RawMessage(config))
					}
				}
			}
			doc.Scopes = append(doc.Scopes, sc)
			origins = append(origins, origin)
			included[sc.ID] = true
		}
	}
	// Submitted scopes follow every folder's, in include order, as
	// ApplyFragment places them.
	doc.Scopes = append(doc.Scopes, submitted...)
	origins = append(origins, submittedOrigins...)
	for i, sc := range doc.Scopes[:owned] {
		if sc.Source == "" && included[sc.Parent] && !own[sc.Parent] {
			c.fail(ptr("scopes", i)+"/parent", "invalid_value", "a scope of the config file cannot sit under an included folder's scope; choose a parent in the config file")
		}
	}
	if len(c.diags) > 0 {
		return nil, nil, invalid(c.diags, down...)
	}
	doc.Includes = doc.Submitted()
	return doc, origins, nil
}

// submittedScopes are the scopes doc holds for the submitted include in,
// with its top scopes under in's parent, which the config file may have
// moved since.
func submittedScopes(doc *Document, in Include) []ScopeConfig {
	source := SubmittedSource(in.Name)
	ids := map[string]bool{}
	var out []ScopeConfig
	for _, sc := range doc.Scopes {
		if sc.Source == source {
			ids[sc.ID] = true
			out = append(out, sc)
		}
	}
	for j := range out {
		if !ids[out[j].Parent] {
			out[j].Parent = in.Parent
		}
	}
	return out
}

// folderScopes reads and checks an included folder's scopes. found is false when
// the folder or its config file does not exist.
func (c *checker) folderScopes(folder, path, parent string) (scopes []ScopeConfig, found bool) {
	data, err := readFragment(filepath.Join(folder, FragmentFile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false
	}
	if err != nil {
		c.fail(path+"/path", "include_unreadable", "the folder's "+FragmentFile+" must be a regular file you own, not writable by others, at most 1 MiB")
		return nil, true
	}
	return c.fragmentScopes(data, path, parent), true
}

// fragmentScopes checks a fragment, { "version": 1, "scopes": [...] },
// reporting at path, and gives each top scope parent.
func (c *checker) fragmentScopes(data []byte, path, parent string) (scopes []ScopeConfig) {
	root, diags := decode(data)
	for _, d := range diags {
		c.fail(strings.TrimSuffix(path+"/"+d.Path, "/"), d.Code, d.Message)
	}
	if root == nil || !c.object(root, path, []string{"version", "scopes"}) {
		return nil
	}
	// c.object has reported a missing version or scopes.
	if v := root.field("version"); v != nil && c.typed(v, path+"/version", kNumber, "integer") && v.num.String() != "1" {
		c.fail(path+"/version", "unsupported_version", "version must be exactly 1")
	}
	list := root.field("scopes")
	if list == nil || !c.typed(list, path+"/scopes", kArray, "array") {
		return nil
	}
	ids := map[string]bool{}
	for j, item := range list.items {
		sc := c.scope(item, ptr(path+"/scopes", j))
		ids[sc.ID] = true
		scopes = append(scopes, sc)
	}
	for j := range scopes {
		switch p := scopes[j].Parent; {
		case p == "":
			scopes[j].Parent = parent
		case p != parent && !ids[p]:
			c.fail(ptr(path+"/scopes", j)+"/parent", "invalid_value", "an included scope's parent is the include's parent or another scope in the same fragment; omit it to use the include's parent")
		}
	}
	return scopes
}

// includeFolder resolves an include path: absolute, or relative to base.
func includeFolder(path, base string) (string, bool) {
	switch {
	case filepath.IsAbs(path):
		return filepath.Clean(path), true
	case strings.HasPrefix(path, "~") || !filepath.IsAbs(base):
		return "", false
	}
	return filepath.Join(base, path), true
}

// readFragment reads a folder's config file once, bounded to MaxSize. It
// lives in a working folder, often a checkout, so it may be readable by
// others but must be a regular file the daemon's user owns that nobody else
// can write.
func readFragment(path string) ([]byte, error) {
	safe := func(info os.FileInfo) error {
		if !info.Mode().IsRegular() || info.Mode().Perm()&0o022 != 0 {
			return ErrUnsafeFile
		}
		if stat, ok := info.Sys().(*syscall.Stat_t); ok && stat.Uid != uint32(os.Getuid()) {
			return ErrUnsafeFile
		}
		return nil
	}
	before, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if err = safe(before); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !os.SameFile(before, info) {
		return nil, ErrUnsafeFile
	}
	data, err := io.ReadAll(io.LimitReader(f, MaxSize+1))
	if err == nil && len(data) > MaxSize {
		return nil, ErrUnsafeFile
	}
	return data, err
}

// remap points a diagnostic about the k-th composed scope at its include.
func remap(path string, origins []string) string {
	rest, ok := strings.CutPrefix(path, "scopes/")
	if !ok {
		return path
	}
	index, tail, _ := strings.Cut(rest, "/")
	k, err := strconv.Atoi(index)
	if err != nil || k < 0 || k >= len(origins) || origins[k] == "" {
		return path
	}
	if tail == "" {
		return origins[k]
	}
	return origins[k] + "/" + tail
}

// IncludeWarnings returns one warning per include whose folder has no config
// file: its scopes stay as last applied, disabled, until it is back.
func IncludeWarnings(data []byte, base string) []string {
	var out []string
	folders, _ := fileFolders(data, base) // The check itself reports one that doesn't parse.
	for _, folder := range folders {
		if _, err := os.Stat(filepath.Join(folder, FragmentFile)); errors.Is(err, fs.ErrNotExist) {
			out = append(out, "include "+folder+" has no "+FragmentFile+": its scopes stay as last applied, disabled, until it is back; remove the include to drop them")
		}
	}
	return out
}

// fileFolders are the folders a config file includes.
func fileFolders(data []byte, base string) ([]string, error) {
	var doc struct {
		Includes []struct {
			Path string `json:"path"`
		} `json:"includes"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	var out []string
	for _, in := range doc.Includes {
		if folder, ok := includeFolder(in.Path, base); ok && in.Path != "" {
			out = append(out, folder)
		}
	}
	return out, nil
}

// folderBindings are the bindings a folder's config file defines as it is now,
// none when there is no file. Only what HeldPaths needs is read of them: a file
// the next apply would refuse for something else still says what it names.
func folderBindings(folder string) ([]BindingEntry, error) {
	data, err := readFragment(filepath.Join(folder, FragmentFile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	var doc struct {
		Scopes []struct {
			Bindings []struct {
				Executor string          `json:"executor"`
				Config   json.RawMessage `json:"config"`
				Grants   []struct {
					Config json.RawMessage `json:"config"`
				} `json:"grants"`
			} `json:"bindings"`
		} `json:"scopes"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	var out []BindingEntry
	for _, sc := range doc.Scopes {
		for _, b := range sc.Bindings {
			binding := BindingEntry{Binding: Binding{Executor: b.Executor, Config: b.Config}}
			for _, g := range b.Grants {
				binding.Grants = append(binding.Grants, Grant{Config: g.Config})
			}
			out = append(out, binding)
		}
	}
	return out, nil
}

// HeldPaths are the parts of the configuration that sit in included folders,
// which the host holds read-only for every confined run (extension.HeldPath):
// each folder's .open-conduit directory, and, unless a policy names it, each
// directory a binding the folder defines reads its playbooks from. playbooks
// names, by executor, the config fields that hold such a directory.
//
// They are those of the generation s and those of the files as they are now,
// the config file at path and each folder's own. What the files say and s
// doesn't is what the next apply makes config, so a run that could change it
// until then would choose what the operator applies.
//
// It fails when what the config file includes can't be told, since that could be
// any folder. A folder whose own file can't be read is held whole, as one
// nothing may launch with write access to (extension.HeldPath.Unread): that
// stops the runs which could change its playbooks and no others. The one thing
// it can't cover is a playbook directory outside the folder that only that file
// names.
func HeldPaths(s *Snapshot, path string, playbooks map[string][]string) ([]extension.HeldPath, error) {
	var out []extension.HeldPath
	seen := map[extension.HeldPath]bool{}
	add := func(h extension.HeldPath) {
		if !seen[h] {
			seen[h] = true
			out = append(out, h)
		}
	}
	hold := func(folder string, bindings []BindingEntry) {
		add(extension.HeldPath{Path: filepath.Join(folder, filepath.Dir(FragmentFile)), Folder: folder})
		for _, b := range bindings {
			configs := []json.RawMessage{b.Config}
			for _, g := range b.Grants {
				configs = append(configs, g.Config)
			}
			for _, raw := range configs {
				var fields map[string]json.RawMessage
				_ = json.Unmarshal(raw, &fields)
				for _, name := range playbooks[b.Executor] {
					var dir string
					if json.Unmarshal(fields[name], &dir) != nil || dir == "" {
						continue
					}
					// As the executor's FolderConfig has it. The host doesn't
					// ask: it would be a call to each package at every launch,
					// and one that isn't running couldn't answer.
					if !filepath.IsAbs(dir) {
						dir = filepath.Join(folder, dir)
					}
					add(extension.HeldPath{Path: filepath.Clean(dir), Folder: folder, Liftable: true})
				}
			}
		}
	}
	if s != nil {
		// The stored document, since an effective scope's bindings are its
		// parents' too, and those aren't the folder's.
		doc, err := Parse(s.Normalized)
		if err != nil {
			return nil, fmt.Errorf("the applied config can't be read: %w", err)
		}
		for _, sc := range doc.Scopes {
			if sc.Source != "" && !strings.HasPrefix(sc.Source, SubmittedSource("")) {
				hold(sc.Source, sc.Bindings)
			}
		}
	}
	data, err := ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return out, nil
	}
	var folders []string
	if err == nil {
		folders, err = fileFolders(data, filepath.Dir(path))
	}
	if err != nil {
		return nil, fmt.Errorf("the config file %s can't be read, so which folders it includes can't be told; fix it (open-conduit config check says what is wrong): %w", path, err)
	}
	for _, folder := range folders {
		bindings, err := folderBindings(folder)
		hold(folder, bindings)
		if err != nil {
			add(extension.HeldPath{Path: folder, Folder: folder, Unread: err.Error()})
		}
	}
	return out, nil
}
