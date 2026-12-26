// Command check-boundaries enforces B01 against Go's resolved production and test
// dependency graph, and against the source of the core and of composition
// (#354): the public contracts and the runtime import no third-party module
// and name no service, executor or workflow, and composition reaches an
// extension (an executor is one) only from the files that wire them. It uses no
// runtime implementations or third-party packages.
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sort"
	"strings"
)

const module = "github.com/open-conduit/open-conduit/"

// setupPackage is the setup extension's module (#243). It ships as an
// installed package, bundled in the release archive, so nothing in this
// module may import it; nor may anything bring back extensions/setup.
const setupPackage = "github.com/open-conduit/extension-setup"

type pkg struct {
	ImportPath string
	ForTest    string
	Imports    []string
	ImportMap  map[string]string
}

func clean(path string) string { return strings.SplitN(path, " [", 2)[0] }
func under(path, prefix string) bool {
	return path == prefix || strings.HasPrefix(path, prefix+"/")
}

// trackerKitUser names the first-party tracker extensions allowed to use the
// shared tracker kit (extensions/tracker): Linear and Jira, and Bitbucket,
// whose pull requests correlate with a tracker's issue keys.
func trackerKitUser(family string) bool {
	return family == "extensions/linear" || family == "extensions/jira" || family == "extensions/bitbucket"
}

// modelKitUser names the first-party executors whose turns a model provider
// answers, allowed to use the shared kit for its refusals, what a turn asks of
// a person and how one is shown (extensions/modelprovider).
func modelKitUser(family string) bool {
	return family == "extensions/chatcompletions" || family == "extensions/codex" || family == "extensions/claudecode" || family == "extensions/antigravity"
}

// runtimeFixtures is the test-only package that drives the production
// runtime over SQLite (internal/runtime/runtimetest).
const runtimeFixtures = "internal/runtime/runtimetest"

// core names the public contracts and the runtime: the packages that hold
// orchestration semantics and so may import only the standard library and
// the modules thirdParty allows, and name no service, executor or workflow.
func core(path string) bool {
	return public(path) || under(path, "protocol") || under(path, "internal/runtime")
}

// thirdParty is the allowlist of modules outside this module and the
// standard library a core package may import, by the core package family
// that may. It is empty: the core reaches a database, a service SDK or a
// telemetry pipeline only through an implementation the composition root
// injects. An entry needs an explicit ownership decision in B01.
var thirdParty = map[string][]string{}

// standard reports whether an import path is the standard library's: its
// first element has no dot (Go reserves those paths).
func standard(path string) bool {
	return !strings.Contains(strings.SplitN(path, "/", 2)[0], ".")
}

// foreign is why a core package may not import a dependency outside this
// module, or "" when it may: a third-party module not in thirdParty, or the
// standard library's database/sql, whose drivers belong to the storage
// implementations behind the storage contract.
func foreign(owner, dependency string) string {
	if standard(dependency) {
		if under(dependency, "database/sql") {
			return "database/sql belongs to a storage implementation"
		}
		return ""
	}
	for family, modules := range thirdParty {
		if under(owner, family) {
			for _, m := range modules {
				if under(dependency, m) {
					return ""
				}
			}
		}
	}
	return "third-party module " + dependency + " is not in the core's allowlist"
}

func public(path string) bool {
	return path == "domain" || path == "extension" || path == "storage" || path == "observability" || path == "protocol" || path == "extension/inproc"
}

// allowed includes the entire permitted project dependency closure, not just
// direct edges. Tests may use the public conformance harness to verify real
// implementations; runtime tests may never substitute conformance/reference.
func allowed(owner, dependency string, test bool) bool {
	if owner == dependency {
		return true
	}
	if under(dependency, runtimeFixtures) && !test && !under(owner, runtimeFixtures) {
		// The runtime's SQLite test fixtures never reach production code.
		return false
	}
	if test && !public(owner) && (dependency == "conformance" || public(dependency)) {
		return true
	}
	if under(dependency, localFS) {
		return stateOwner(owner, test)
	}
	switch {
	case owner == "domain":
		return false
	case owner == "extension", owner == "storage", owner == "observability":
		return dependency == "domain"
	case owner == "extension/inproc":
		// The in-process extension contract (issue #66) is stated in the
		// public contracts and the protocol's configure shape only, so a
		// first-party extension reaches nothing an installed package could not.
		return public(dependency)
	case owner == "protocol":
		// The extracted subprocess protocol (07-01) describes the public
		// contracts on the wire; it never reaches an implementation.
		return public(dependency)
	case strings.HasPrefix(owner, "protocol/"):
		// The wire transport, the extension-side SDK and the example
		// external extension and executor (07-02) use only the public
		// contracts and the protocol, exactly as a third party would.
		return public(dependency) || under(dependency, "protocol")
	case under(owner, "internal/extproc"):
		// The host runtime for extension processes (07-02) adapts the
		// protocol onto the public contracts and the runtime's trusted
		// acceptance, causal and timer surfaces; never SQLite, bootstrap
		// or another extension.
		return public(dependency) || under(dependency, "protocol") || under(dependency, "internal/runtime") || under(dependency, "internal/extproc")
	case under(owner, "internal/certify"):
		// The extension conformance runner (07-03) starts a package exactly
		// as the daemon does: the host runtime behind real SQLite and
		// artifact stores, judged by the public conformance checks (never
		// the reference doubles, bootstrap or an extension).
		return public(dependency) || under(dependency, "protocol") || under(dependency, "internal/extproc") || under(dependency, "internal/runtime") || under(dependency, "internal/storage/sqlite") || under(dependency, "internal/artifacts") || under(dependency, "internal/certify") || dependency == "conformance"
	case under(owner, "conformance"):
		return public(dependency) || under(dependency, "conformance")
	case under(owner, runtimeFixtures):
		// The runtime's test fixtures (#355) drive the production runtime
		// over real SQLite and the public conformance clock and suites;
		// never the reference doubles, bootstrap or an extension.
		return public(dependency) || under(dependency, "internal/runtime") || under(dependency, "internal/storage/sqlite") || dependency == "conformance"
	case under(owner, "internal/runtime"):
		// The runtime's own tests may run it over real SQLite, through
		// runtimeFixtures; production runtime code never may.
		return public(dependency) || under(dependency, "internal/runtime") || test && under(dependency, "internal/storage/sqlite")
	case under(owner, "internal/storage/sqlite"):
		return dependency == "domain" || dependency == "storage" || under(dependency, "internal/storage/sqlite")
	case under(owner, "internal/storage/postgres"):
		// The PostgreSQL coordination store (#923) implements the storage
		// contract as SQLite does, and reaches nothing else of this module's:
		// never SQLite, the runtime or an extension.
		return dependency == "domain" || dependency == "storage" || under(dependency, "internal/storage/postgres")
	case under(owner, "internal/artifacts"):
		return dependency == "domain" || dependency == "storage" || under(dependency, "internal/artifacts")
	case under(owner, "internal/backup"):
		// Bundles compose over the storage lifecycle contract (#767); only
		// the package's own tests pick a real backend.
		return dependency == "domain" || dependency == "storage" || under(dependency, "internal/backup") || test && under(dependency, "internal/storage/sqlite") || under(dependency, "internal/artifacts")
	case under(owner, "internal/telemetry"):
		// Lifecycle export pipeline: public contracts plus the OpenTelemetry API.
		return public(dependency) || under(dependency, "internal/telemetry")
	case under(owner, "internal/provenance"):
		// Sigstore signature verification (#710): the standard library and
		// sigstore-go, nothing of this module's. The entrypoint wires it in,
		// so internal/cli and the os toolbelt don't carry it.
		return under(dependency, "internal/provenance")
	case under(owner, "internal/config"):
		return dependency == "domain" || dependency == "extension" || under(dependency, "internal/config")
	case under(owner, "client"):
		return public(dependency) || under(dependency, "client")
	case under(owner, "extensiontest"):
		// The harness a package's own repository tests with (#259) runs the
		// daemon as a built binary and drives it as any operator would:
		// public packages and client only, never internal/.
		return public(dependency) || under(dependency, "client") || under(dependency, "extensiontest")
	case under(owner, "internal/management"):
		return public(dependency) || under(dependency, "internal/management") || under(dependency, "internal/runtime") || under(dependency, "internal/config")
	case under(owner, "internal/cli"), under(owner, "internal/tui"):
		return public(dependency) || under(dependency, "client") || under(dependency, "internal/cli") || under(dependency, "internal/tui")
	case under(owner, "internal/web"):
		// The browser view (like the TUI) is a management client only.
		return public(dependency) || under(dependency, "client") || under(dependency, "internal/cli") || under(dependency, "internal/web")
	case under(owner, "extensions/tracker/pkg"):
		// The kit's package entry point serves a tracker over the protocol
		// (#428), as an extension's own does: the kit, public contracts and
		// the protocol and SDK, never its examples.
		return public(dependency) || under(dependency, "extensions/tracker") || (under(dependency, "protocol") && !under(dependency, "protocol/examples"))
	case under(owner, "extensions/tracker"):
		// The shared tracker kit (06-01) is public contracts only.
		return public(dependency) || under(dependency, "extensions/tracker")
	case under(owner, "extensions/modelprovider"):
		// The shared model provider kit (#1176) is public contracts only.
		return public(dependency)
	case under(owner, "extensions"):
		// An extension (an executor is one that declares an executor) lives
		// in extensions/<name>: its library, its package entry point and
		// certification fixture. It uses the public contracts, the public
		// management client, the egress gateway and the protocol and SDK a
		// third party would serve it with, never the protocol's examples,
		// another implementation or the host. The tracker extensions share
		// the public-only tracker kit, and the model executors the
		// public-only model provider kit.
		parts := strings.Split(owner, "/")
		family := strings.Join(parts[:min(len(parts), 2)], "/")
		if trackerKitUser(family) && under(dependency, "extensions/tracker") {
			return true
		}
		if modelKitUser(family) && under(dependency, "extensions/modelprovider") {
			return true
		}
		return public(dependency) || under(dependency, "client") || under(dependency, "gateway") || under(dependency, family) || (under(dependency, "protocol") && !under(dependency, "protocol/examples"))
	case owner == "cmd/os":
		return public(dependency) || under(dependency, "client") || under(dependency, "internal/cli")
	case under(owner, "gateway"):
		// The egress gateway (#728): the allowlisting proxy and toolbelt
		// forward any container provider puts in front of a run, as a
		// library or as the released image. Public contracts only, so an
		// extension can import it without reaching another extension.
		return public(dependency) || under(dependency, "gateway")
	case owner == "cmd/open-conduit-gateway":
		// The gateway image's program: the gateway and public contracts only.
		return public(dependency) || under(dependency, "gateway")
	case under(owner, "internal/bootstrap"), owner == "cmd/open-conduit", under(owner, "integration"):
		// Composition and integration tests assemble implementations. Production
		// code must still never acquire volatile reference doubles; it reaches
		// the public conformance checks only through the certification runner
		// (07-03), which ships them as `open-conduit extension certify`.
		return test || !under(dependency, "conformance") || dependency == "conformance"
	case owner == "scripts/check-boundaries":
		return false
	default:
		// A new package needs a rule here before it can import anything (B10).
		return false
	}
}

// localFS judges whether a path can hold live state (#696). It imports
// nothing of this module's.
const localFS = "internal/localfs"

// stateOwner names the packages that open live state, and what composes
// them: the runtime only from its tests, which run over real SQLite.
func stateOwner(owner string, test bool) bool {
	for _, p := range []string{"internal/storage/sqlite", "internal/artifacts", "internal/backup", "internal/management", "internal/certify", runtimeFixtures, "internal/bootstrap", "cmd/open-conduit", "integration"} {
		if under(owner, p) {
			return true
		}
	}
	return test && under(owner, "internal/runtime")
}

func violations(packages []pkg) []string {
	graph := map[string]pkg{}
	for _, p := range packages {
		graph[p.ImportPath] = p
	}
	var errors []string
	for _, root := range packages {
		owner := root.ImportPath
		if root.ForTest != "" {
			owner = root.ForTest
		}
		owner = clean(owner)
		if !strings.HasPrefix(owner, module) || strings.HasSuffix(owner, ".test") {
			continue // Go-generated test mains are composition, not source packages.
		}
		owner = strings.TrimPrefix(owner, module)
		seen := map[string]bool{}
		var visit func(pkg, []string)
		visit = func(current pkg, chain []string) {
			for _, imported := range current.Imports {
				if mapped, ok := current.ImportMap[imported]; ok {
					imported = mapped
				}
				if seen[imported] {
					continue
				}
				seen[imported] = true
				next := append(append([]string{}, chain...), imported)
				dependency := clean(imported)
				if !strings.HasPrefix(dependency, module) && core(owner) && root.ForTest == "" && !under(owner, runtimeFixtures) {
					// Only production core code: the runtime's tests and
					// their fixtures may run it over real SQLite. Keep walking: a module that bridges back into this one
					// is reported for that edge as well.
					if why := foreign(owner, dependency); why != "" {
						errors = append(errors, fmt.Sprintf("%s: %s, via %s", root.ImportPath, why, strings.Join(next, " -> ")))
					}
				}
				if under(dependency, setupPackage) || under(dependency, module+"extensions/setup") {
					errors = append(errors, fmt.Sprintf("%s: the setup extension is an installed package and is never imported, via %s", root.ImportPath, strings.Join(next, " -> ")))
					continue
				}
				if strings.HasPrefix(dependency, module) && !allowed(owner, strings.TrimPrefix(dependency, module), root.ForTest != "") {
					errors = append(errors, fmt.Sprintf("%s: forbidden dependency via %s", root.ImportPath, strings.Join(next, " -> ")))
					continue
				}
				if child, ok := graph[imported]; ok {
					visit(child, next)
				}
			}
		}
		visit(root, []string{root.ImportPath})
	}
	sort.Strings(errors)
	return errors
}

func main() {
	command := exec.Command("go", "list", "-deps", "-test", "-json", "./...")
	command.Stderr = os.Stderr
	output, err := command.Output()
	if err != nil {
		fmt.Fprintln(os.Stderr, "boundary check: go list failed:", err)
		os.Exit(1)
	}
	decoder := json.NewDecoder(strings.NewReader(string(output)))
	var packages []pkg
	for {
		var p pkg
		if err := decoder.Decode(&p); err == io.EOF {
			break
		} else if err != nil {
			fmt.Fprintln(os.Stderr, "boundary check: invalid go list output:", err)
			os.Exit(1)
		}
		packages = append(packages, p)
	}
	failures := violations(packages)
	source, err := sourceViolations(".")
	if err != nil {
		fmt.Fprintln(os.Stderr, "boundary check:", err)
		os.Exit(1)
	}
	if failures = append(failures, source...); len(failures) > 0 {
		for _, failure := range failures {
			fmt.Fprintln(os.Stderr, failure)
		}
		os.Exit(1)
	}
	fmt.Println("B01 boundaries: production and test dependency closures, core vocabulary and composition imports pass")
}
