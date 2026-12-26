package clitransport

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"testing"
	"time"

	"goodkind.io/clyde/internal/livetrack"
)

func TestHelperCLIProcess(t *testing.T) {
	if os.Getenv("CLYDE_CLITRANSPORT_HELPER") != "1" {
		return
	}

	mode := os.Getenv("CLYDE_CLITRANSPORT_HELPER_MODE")
	switch mode {
	case "crash":
		_, _ = fmt.Fprintln(os.Stderr, "simulated crash stderr")
		os.Exit(42)
	default:
		scanner := bufio.NewScanner(os.Stdin)
		for scanner.Scan() {
			_, _ = fmt.Fprintln(os.Stdout, "echo:"+scanner.Text())
		}

		os.Exit(0)
	}
}

func helperSpec(mode string) ProcessSpec {
	return ProcessSpec{
		Provider: "antigravity",
		Binary:   os.Args[0],
		Args:     []string{"-test.run=TestHelperCLIProcess"},
		Env: []string{
			"CLYDE_CLITRANSPORT_HELPER=1",
			"CLYDE_CLITRANSPORT_HELPER_MODE=" + mode,
		},
		Dir: "",
	}
}

func TestSupervisorSpawnEchoAndQuiesce(t *testing.T) {
	t.Parallel()

	group := livetrack.NewGroup(livetrack.GroupOptions{Log: nil})
	sup := NewSupervisor(group, nil)

	proc, err := sup.Spawn(t.Context(), helperSpec("echo"))
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}

	if _, err := io.WriteString(proc.Stdin(), "hello\n"); err != nil {
		t.Fatalf("write stdin: %v", err)
	}

	reader := bufio.NewReader(proc.Stdout())
	line, err := reader.ReadString('\n')
	if err != nil || line != "echo:hello\n" {
		t.Fatalf("stdout line = %q err = %v, want echo:hello\\n", line, err)
	}

	proc.Touch()
	group.Quiesce(
		t.Context(),
		"test.shutdown",
		livetrack.Budget{Cap: 5 * time.Second, IdleGrace: 100 * time.Millisecond},
	)

	select {
	case <-proc.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("child process did not exit after Quiesce")
	}
}

func TestSupervisorDetectsUnexpectedCrashAndCapturesStderr(t *testing.T) {
	t.Parallel()

	group := livetrack.NewGroup(livetrack.GroupOptions{Log: nil})
	sup := NewSupervisor(group, nil)

	proc, err := sup.Spawn(t.Context(), helperSpec("crash"))
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}

	select {
	case <-proc.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("crashed process did not signal Done")
	}

	if proc.WaitErr() == nil {
		t.Fatal("expected non-nil WaitErr for crashed process")
	}

	if tail := proc.StderrTail(); tail != "simulated crash stderr\n" {
		t.Fatalf("StderrTail = %q, want simulated crash stderr", tail)
	}

	if err := proc.Close("cleanup"); err != nil {
		t.Fatalf("Close after crash: %v", err)
	}

	if _, err := sup.Spawn(
		context.Background(),
		ProcessSpec{
			Provider: "antigravity",
			Binary:   "",
			Args:     nil,
			Env:      nil,
			Dir:      "",
		},
	); err == nil {
		t.Fatal("expected error for empty binary")
	}
}
