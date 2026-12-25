package claudecode

import (
	"context"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/open-conduit/open-conduit/extension"
)

// instructionFiles are what claude reads a project's instructions from as it
// starts in the project's root. It decides itself which of them count: it reads
// AGENTS.md only where there is no CLAUDE.md, say. Rules, skills and settings
// that act on the project's files come with the workspace.
var instructionFiles = []string{"CLAUDE.md", "CLAUDE.local.md", ".claude/CLAUDE.md", rulesDir, "AGENTS.md", ".claude/AGENTS.md"}

const (
	rulesDir = ".claude/rules/"
	// importHops is how far claude follows one import to the next.
	importHops = 4
)

// bringInstructions puts the project's instructions in dir, where a run that
// has no workspace yet starts, so claude reads them there as it would in one.
// They are as they are at the version the Work is at, and take the place of
// what an earlier run was given. It returns the files, and whether some
// couldn't be read. When none could, the earlier ones stay.
func bringInstructions(ctx context.Context, resources extension.ResourceBroker, dir string) (files map[string]string, unread bool, err error) {
	files = map[string]string{}
	asked, next := map[string]bool{}, instructionFiles
	for hop := 0; len(next) > 0 && hop <= importHops; hop++ {
		res, err := resources.Acquire(ctx, extension.ResourceRequest{Files: next})
		if err != nil {
			return nil, false, err
		}
		if unread = res.Unread; unread {
			break
		}
		for _, name := range next {
			asked[name] = true
		}
		next = nil
		for name, text := range res.Files {
			if strings.HasPrefix(name, rulesDir) && !asked[name] && path.Ext(name) != ".md" {
				continue
			}
			files[name] = text
			for _, to := range imports(name, text) {
				if !asked[to] && !slices.Contains(next, to) {
					next = append(next, to)
				}
			}
		}
		next = slices.DeleteFunc(next, func(name string) bool { _, have := files[name]; return have })
	}
	if unread && len(files) == 0 {
		return nil, true, nil
	}
	return files, unread, extension.WriteWorkspaceFiles(dir, instructionFiles, files)
}

var (
	// importPath is an import: an @ that starts a word, and a path in which a
	// space is escaped.
	importPath = regexp.MustCompile(`(?:^|\s)@((?:[^\s\\]|\\ )+)`)
	codeSpan   = regexp.MustCompile("`[^`\n]*`")
)

// imports are the files of the project that a file of instructions imports
// (`@docs/style.md`), by their path from its root. Claude reads none from a
// code span or block, and one outside the project is no part of it.
func imports(from, text string) []string {
	var prose strings.Builder
	fence := ""
	for _, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(line)
		mark := trimmed[:len(trimmed)-len(strings.TrimLeft(trimmed, "`"))]
		if mark == "" {
			mark = trimmed[:len(trimmed)-len(strings.TrimLeft(trimmed, "~"))]
		}
		switch {
		case fence != "":
			if strings.HasPrefix(mark, fence) && mark == trimmed {
				fence = ""
			}
		case len(mark) >= 3:
			fence = mark
		default:
			prose.WriteString(line + "\n")
		}
	}
	var out []string
	for _, m := range importPath.FindAllStringSubmatch(codeSpan.ReplaceAllString(prose.String(), " "), -1) {
		to, _, _ := strings.Cut(strings.ReplaceAll(m[1], `\ `, " "), "#")
		if to == "" || strings.HasPrefix(to, "/") || strings.HasPrefix(to, "~") || strings.HasSuffix(to, "/") {
			continue
		}
		if to = path.Join(path.Dir(from), to); extension.ResourceFileName(to) && !slices.Contains(out, to) {
			out = append(out, to)
		}
	}
	return out
}
