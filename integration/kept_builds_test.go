package integration_test

import (
	"bufio"
	"fmt"
	"os"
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
// than each when the first test wants it, holds the builds until standard
// input closes (the pool has finished, or died), and then removes them as
// any run does. A test that gets to a build first builds it itself and the
// keeper waits for it, as two test processes do.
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
	var wg sync.WaitGroup
	for i, b := range builds {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := b.build(); err != nil {
				failed[i] = fmt.Errorf("%s: %w", b.name, err)
			}
		}()
	}
	wg.Wait()
	code := 0
	for _, err := range failed {
		if err != nil {
			fmt.Println(err)
			code = 1
		}
	}
	fmt.Printf("built what the tests share in %s\n", time.Since(began).Round(time.Millisecond))
	_, _ = bufio.NewReader(os.Stdin).ReadByte()
	removeKeptDirs()
	return code
}
