package daemon

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"
)

const (
	predecessorTestSupervisorPID = 100
	predecessorTestSelfPID       = 201
	predecessorTestOldWorkerPID  = 200
)

func supervisedPID(context.Context) (int, bool, error) {
	return predecessorTestSupervisorPID, true, nil
}

func startPredecessorWait(probe predecessorProbe) <-chan bool {
	result := make(chan bool, 1)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	go func() {
		result <- awaitPredecessorExit(context.Background(), log, probe)
	}()

	return result
}

func TestAwaitPredecessorExitReturnsTrueWhenOnlySelfRemains(t *testing.T) {
	ticks := make(chan time.Time)
	childLists := make(chan []int, 3)
	childLists <- []int{predecessorTestOldWorkerPID, predecessorTestSelfPID}
	childLists <- []int{predecessorTestOldWorkerPID, predecessorTestSelfPID}
	childLists <- []int{predecessorTestSelfPID}
	probe := predecessorProbe{
		supervisorPID: supervisedPID,
		children: func(pid int) ([]int, error) {
			if pid != predecessorTestSupervisorPID {
				t.Errorf("children pid = %d, want %d", pid, predecessorTestSupervisorPID)
			}

			return <-childLists, nil
		},
		selfPID:  predecessorTestSelfPID,
		ticks:    ticks,
		deadline: nil,
	}

	result := startPredecessorWait(probe)
	ticks <- time.Time{}
	ticks <- time.Time{}

	if exited := <-result; !exited {
		t.Fatal("awaitPredecessorExit = false, want true after children became [self]")
	}

	if remaining := len(childLists); remaining != 0 {
		t.Fatalf("unread child lists = %d, want 0", remaining)
	}
}

func TestAwaitPredecessorExitReturnsFalseWhenDeadlineFires(t *testing.T) {
	deadline := make(chan time.Time)
	checked := make(chan bool, 1)
	probe := predecessorProbe{
		supervisorPID: supervisedPID,
		children: func(int) ([]int, error) {
			checked <- true

			return []int{predecessorTestOldWorkerPID, predecessorTestSelfPID}, nil
		},
		selfPID:  predecessorTestSelfPID,
		ticks:    nil,
		deadline: deadline,
	}

	result := startPredecessorWait(probe)
	<-checked
	deadline <- time.Time{}

	if exited := <-result; exited {
		t.Fatal("awaitPredecessorExit = true, want false after the deadline fired")
	}
}

func TestAwaitPredecessorExitReturnsTrueWhenChildrenUnsupported(t *testing.T) {
	probe := predecessorProbe{
		supervisorPID: supervisedPID,
		children: func(int) ([]int, error) {
			return nil, nil
		},
		selfPID:  predecessorTestSelfPID,
		ticks:    nil,
		deadline: nil,
	}

	result := startPredecessorWait(probe)

	if exited := <-result; !exited {
		t.Fatal("awaitPredecessorExit = false, want true when children is unsupported")
	}
}

func TestAwaitPredecessorExitWaitsWhenSupervisorPIDInvalid(t *testing.T) {
	ticks := make(chan time.Time, 1)
	ticks <- time.Time{}
	supervisorPIDs := make(chan int, 2)
	supervisorPIDs <- 0
	supervisorPIDs <- predecessorTestSupervisorPID
	probe := predecessorProbe{
		supervisorPID: func(context.Context) (int, bool, error) {
			return <-supervisorPIDs, true, nil
		},
		children: func(pid int) ([]int, error) {
			if pid <= 0 {
				return nil, nil
			}

			return []int{predecessorTestSelfPID}, nil
		},
		selfPID:  predecessorTestSelfPID,
		ticks:    ticks,
		deadline: nil,
	}

	result := startPredecessorWait(probe)

	if exited := <-result; !exited {
		t.Fatal("awaitPredecessorExit = false, want true after a valid supervisor pid")
	}

	if remaining := len(supervisorPIDs); remaining != 0 {
		t.Fatalf("unread supervisor pids = %d, want 0", remaining)
	}
}
