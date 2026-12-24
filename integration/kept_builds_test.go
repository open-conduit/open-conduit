package integration_test

import (
	"bufio"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"
)

// keepBuildsEnv makes the test binary the keeper of what this package's
// tests build and share: the drill daemon, the toolbelt, and the example,
// control, off-host and setup packages. scripts/test-pool runs the tests
// in many short processes (its -keeper flag names this variable), and a
// shared build lasts only while a process holds it, so without a keeper
// each is removed and built again whenever no test process happens to hold
// it.
const keepBuildsEnv = "OC_TEST_KEEP_BUILDS"

// keepBuildsMain builds everything the tests share, all at once rather
// than each when the first test wants it, says so, holds the builds until
// standard input closes (the pool has finished, or died), and then removes
// them as any run does. The pool starts its tests once it has the line, so
// what a build costs is no test's time. A build that fails is reported and
// ends the keeper without the line: every test that wanted it would fail.
func keepBuildsMain() int {
	_ = os.Unsetenv(keepBuildsEnv)
	builds := []struct {
		name  string
		build func() error
	}{
		{"the drill daemon", func() error { _, err := builtDaemon(); return err }},
		// The tests fall back on the test binary when cmd/os can't be
		// built, so that is no failure here either.
		{"the toolbelt", func() error { builtToolbelt(); return nil }},
		{"the example extensions", buildExtensionBinaries},
		{"the control package", buildPackageBinaries},
		{"the off-host package", buildOffhostBinaries},
		{"the setup package", func() error { _, err := buildSetupPackage(); return err }},
	}
	began := time.Now()
	failed := make([]error, len(builds))
	took := make([]string, len(builds))
	var wg sync.WaitGroup
	for i, b := range builds {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := b.build(); err != nil {
				failed[i] = fmt.Errorf("%s: %w", b.name, err)
			}
			took[i] = fmt.Sprintf("%s %s", b.name, time.Since(began).Round(time.Second))
		}()
	}
	wg.Wait()
	code := 0
	for _, err := range failed {
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			code = 1
		}
	}
	if code == 0 {
		// The line the pool waits for before it starts a test, with when
		// each build was there: every test waits for the slowest.
		fmt.Printf("built what the tests share in %s: %s\n", time.Since(began).Round(time.Second), strings.Join(took, ", "))
		_, _ = bufio.NewReader(os.Stdin).ReadByte()
	}
	removeKeptDirs()
	return code
}
