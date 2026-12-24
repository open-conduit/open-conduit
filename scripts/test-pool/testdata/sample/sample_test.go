// Package sample is the package scripts/test-pool's own tests run the pool
// over. Each test appends its name to the file POOL_SAMPLE_LOG names, with
// the process that ran it, so a test can see who ran what.
package sample

import (
	"bufio"
	"fmt"
	"os"
	"testing"
)

func TestMain(m *testing.M) {
	if os.Getenv("POOL_SAMPLE_KEEPER") != "" {
		// The keeper: say when it is ready, and stay until standard
		// input closes. POOL_SAMPLE_KEEPER_FAILS makes it fail, "early"
		// before it is ready and otherwise at the end.
		note("keeper")
		fails := os.Getenv("POOL_SAMPLE_KEEPER_FAILS")
		if fails == "early" {
			fmt.Fprintln(os.Stderr, "the keeper could not make it")
			os.Exit(1)
		}
		fmt.Println("kept one thing")
		_, _ = bufio.NewReader(os.Stdin).ReadByte()
		note("keeper released")
		if fails != "" {
			fmt.Println("the keeper could not keep it")
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func note(what string) {
	path := os.Getenv("POOL_SAMPLE_LOG")
	if path == "" {
		return
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		panic(err)
	}
	defer f.Close()
	fmt.Fprintf(f, "%d %s\n", os.Getpid(), what)
}

func TestOne(t *testing.T)   { note(t.Name()) }
func TestTwo(t *testing.T)   { note(t.Name()) }
func TestThree(t *testing.T) { note(t.Name()) }
func TestFour(t *testing.T)  { note(t.Name()) }
func TestFive(t *testing.T)  { note(t.Name()) }

// TestWithSubtests has parallel subtests, whose time the testing package
// leaves out of the duration it prints for their parent.
func TestWithSubtests(t *testing.T) {
	note(t.Name())
	for _, name := range []string{"a", "b"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			t.Log("in subtest", name)
		})
	}
}

func TestSkips(t *testing.T) {
	note(t.Name())
	t.Skip("nothing to do here")
}

// TestFails fails when POOL_SAMPLE_FAIL is set, having said why.
func TestFails(t *testing.T) {
	note(t.Name())
	if os.Getenv("POOL_SAMPLE_FAIL") != "" {
		t.Log("the reason it failed")
		t.Fatal("failed on purpose")
	}
}

// TestDies ends the whole process when POOL_SAMPLE_DIE is set, as a panic
// in a goroutine or a timeout would.
func TestDies(t *testing.T) {
	note(t.Name())
	if os.Getenv("POOL_SAMPLE_DIE") != "" {
		fmt.Println("about to die")
		os.Exit(3)
	}
}

// TestAloneMeasures is one the pool's tests run on their own.
func TestAloneMeasures(t *testing.T) {
	note(t.Name())
	t.Log("measured: 42")
}

func Example_note() {
	note("Example_note")
	fmt.Println("ok")
	// Output: ok
}

func BenchmarkNothing(b *testing.B) {
	note("BenchmarkNothing")
}
