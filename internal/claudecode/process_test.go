//go:build unix

package claudecode

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"paperless-gpt/internal/llmerrors"
)

// setMaxConcurrent replaces the process slot pool for one test.
func setMaxConcurrent(t *testing.T, n int) {
	t.Helper()
	initSlots()
	old := slots.ch
	slots.ch = make(chan struct{}, n)
	t.Cleanup(func() { slots.ch = old })
}

// processAlive reports whether a process with this PID still exists.
func processAlive(pid int) bool {
	return syscall.Kill(pid, 0) == nil
}

// readPID reads a PID the stub wrote, waiting briefly for the file.
func readPID(t *testing.T, path string) int {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		data, err := os.ReadFile(path)
		if err == nil {
			if pid, convErr := strconv.Atoi(strings.TrimSpace(string(data))); convErr == nil && pid > 0 {
				return pid
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("stub did not write a PID to %s (last error: %v)", path, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// waitGone waits until the process has disappeared.
func waitGone(t *testing.T, pid int, what string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for processAlive(pid) {
		if time.Now().After(deadline) {
			t.Fatalf("%s (pid %d) survived the call", what, pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// spawnsChild is a stub body: the CLI starts a child that would run for a
// minute, records both PIDs, and then keeps running itself. The child
// inherits stdout, like a real grandchild would.
const spawnsChild = `sleep 60 &
echo $! > "$rec/childpid"
echo $$ > "$rec/pid"
sleep 60`

// A call that reaches its timeout ends about then, as a temporary failure,
// and neither the CLI nor a process it started is left running.
func TestRun_TimeoutKillsTheProcessGroup(t *testing.T) {
	stub := fakeCLI(t, spawnsChild)
	t.Setenv("CLAUDE_CODE_TIMEOUT", "500ms")
	p := NewFromEnv("haiku")

	start := time.Now()
	_, err := p.Call(context.Background(), "hi")
	elapsed := time.Since(start)

	assertClass(t, err, llmerrors.ErrTransient)
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "CLAUDE_CODE_TIMEOUT") {
		t.Errorf("unexpected error: %v", err)
	}
	if elapsed > 500*time.Millisecond+exitGrace+2*time.Second {
		t.Errorf("the call overran its timeout: %s", elapsed)
	}
	waitGone(t, readPID(t, filepath.Join(stub.dir, "pid")), "the CLI")
	waitGone(t, readPID(t, filepath.Join(stub.dir, "childpid")), "the CLI's child")
}

// Cancelling the caller's context ends the call promptly, keeps the context
// error visible without an error class, and kills the whole group.
func TestRun_CancelKillsTheProcessGroup(t *testing.T) {
	stub := fakeCLI(t, spawnsChild)
	p := NewFromEnv("haiku")
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		readPID(t, filepath.Join(stub.dir, "pid"))
		cancel()
	}()

	start := time.Now()
	_, err := p.Call(ctx, "hi")
	elapsed := time.Since(start)

	assertClass(t, err, nil)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("the cancellation must stay visible: %v", err)
	}
	if elapsed > exitGrace+5*time.Second {
		t.Errorf("the call did not end promptly: %s", elapsed)
	}
	waitGone(t, readPID(t, filepath.Join(stub.dir, "pid")), "the CLI")
	waitGone(t, readPID(t, filepath.Join(stub.dir, "childpid")), "the CLI's child")
}

// A CLI that finishes normally but leaves a child behind still returns its
// answer without waiting for the child, and the child is killed.
func TestRun_LeftoverChildIsKilledAfterSuccess(t *testing.T) {
	stub := fakeCLI(t, `sleep 60 &
echo $! > "$rec/childpid"
cat '`+fixture(t, "success_text")+`'`)
	p := NewFromEnv("haiku")

	start := time.Now()
	reply, err := p.Call(context.Background(), "hi")
	if err != nil || reply != "OK" {
		t.Fatalf("reply=%q err=%v", reply, err)
	}
	if elapsed := time.Since(start); elapsed > exitGrace+5*time.Second {
		t.Errorf("the call waited for the leftover child: %s", elapsed)
	}
	waitGone(t, readPID(t, filepath.Join(stub.dir, "childpid")), "the leftover child")
}

// No more than the configured number of CLI processes run at once, however
// many calls arrive, and across provider values.
func TestRun_ConcurrencyCap(t *testing.T) {
	setMaxConcurrent(t, 2)
	// The stub counts itself in and out through marker files and records the
	// highest number of markers it ever saw.
	stub := fakeCLI(t, `touch "$rec/running.$$"
ls "$rec" | grep -c '^running\.' >> "$rec/seen"
sleep 0.4
rm -f "$rec/running.$$"
cat '`+fixture(t, "success_text")+`'`)

	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// Text and vision use separate provider values; the cap is shared.
			model := "haiku"
			if i%2 == 1 {
				model = "sonnet"
			}
			_, err := NewFromEnv(model).Call(context.Background(), "hi")
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Errorf("call failed: %v", err)
		}
	}

	peak := 0
	lines := strings.Fields(stub.read(t, "seen"))
	for _, line := range lines {
		if n, _ := strconv.Atoi(line); n > peak {
			peak = n
		}
	}
	if len(lines) != 8 {
		t.Errorf("want 8 runs, the stub recorded %d", len(lines))
	}
	if peak > 2 {
		t.Errorf("%d CLI processes ran at once, the cap is 2", peak)
	}
	if peak < 2 {
		t.Errorf("expected the cap of 2 to be used, peak was %d", peak)
	}
}

// A call waiting for a free slot gives up when its context ends, without
// starting a process.
func TestRun_WaitingForASlotHonoursTheContext(t *testing.T) {
	setMaxConcurrent(t, 1)
	stub := fakeCLI(t, `echo started >> "$rec/starts"
sleep 1
cat '`+fixture(t, "success_text")+`'`)

	first := make(chan error, 1)
	go func() {
		_, err := NewFromEnv("haiku").Call(context.Background(), "hi")
		first <- err
	}()
	// Let the first call take the only slot.
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(stub.dir, "starts")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the first call never started")
		}
		time.Sleep(10 * time.Millisecond)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, err := NewFromEnv("haiku").Call(ctx, "hi")
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "process slot") {
		t.Errorf("unexpected error: %v", err)
	}
	assertClass(t, err, nil)

	if err := <-first; err != nil {
		t.Errorf("the first call failed: %v", err)
	}
	if starts := strings.Count(stub.read(t, "starts"), "started"); starts != 1 {
		t.Errorf("the waiting call must not start a process, %d were started", starts)
	}
}

func TestMaxConcurrentFromEnv(t *testing.T) {
	t.Setenv("CLAUDE_CLI_MAX_CONCURRENT", "")
	if n, err := MaxConcurrentFromEnv(); err != nil || n != 2 {
		t.Errorf("default = %d, %v", n, err)
	}
	t.Setenv("CLAUDE_CLI_MAX_CONCURRENT", "5")
	if n, err := MaxConcurrentFromEnv(); err != nil || n != 5 {
		t.Errorf("got %d, %v", n, err)
	}
	for _, bad := range []string{"0", "-1", "two", "1.5"} {
		t.Setenv("CLAUDE_CLI_MAX_CONCURRENT", bad)
		if _, err := MaxConcurrentFromEnv(); err == nil {
			t.Errorf("%q must be rejected", bad)
		}
	}
}
