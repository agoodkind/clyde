package clitransport

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"testing"
	"testing/synctest"
)

func TestRPCClientCorrelatesRepliesAfterCancellation(t *testing.T) {
	t.Parallel()

	input, stdin := io.Pipe()
	stdout, output := io.Pipe()
	defer input.Close()
	defer output.Close()

	notices := make(chan string, 1)
	client := NewRPCClient(
		stdin,
		stdout,
		"",
		1024,
		func(_ *RPCClient, message RPCEnvelope) {
			notices <- message.Method
		},
		nil,
	)
	defer client.Close()
	requests := json.NewDecoder(input)
	start := func(ctx context.Context, method string) (RPCEnvelope, <-chan rpcReply) {
		t.Helper()
		received := make(chan rpcReply, 1)
		go func() {
			result, err := client.Call(ctx, method, nil)
			received <- rpcReply{result: result, err: err}
		}()
		var request RPCEnvelope
		if err := requests.Decode(&request); err != nil {
			t.Fatal(err)
		}

		if request.Method != method || request.JSONRPC != "" {
			t.Fatalf("unexpected request %+v", request)
		}

		return request, received
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	first, cancelled := start(ctx, "first")
	second, pending := start(t.Context(), "second")
	cancel()
	if reply := <-cancelled; !errors.Is(reply.err, context.Canceled) {
		t.Fatalf("canceled call returned %v", reply.err)
	}

	writer := json.NewEncoder(output)

	for _, message := range []RPCEnvelope{
		{ID: first.ID, Result: json.RawMessage(`"late"`)},
		{Method: "textDelta"},
		{ID: second.ID, Result: json.RawMessage(`"ok"`)},
	} {
		if err := writer.Encode(message); err != nil {
			t.Fatal(err)
		}
	}

	reply := <-pending
	if reply.err != nil || string(reply.result) != `"ok"` || <-notices != "textDelta" {
		t.Fatalf("unexpected call result %+v", reply)
	}

	_, waiting := start(t.Context(), "last")
	if err := output.Close(); err != nil {
		t.Fatal(err)
	}

	if reply := <-waiting; !errors.Is(reply.err, errRPCClosed) {
		t.Fatalf("worker exit returned %v", reply.err)
	}
}

func TestBlockedNotificationDoesNotBlockReply(t *testing.T) {
	t.Parallel()
	synctest.Test(
		t,
		func(t *testing.T) {
			input, stdin := io.Pipe()
			stdout, output := io.Pipe()
			defer input.Close()
			defer output.Close()

			release := make(chan struct{})
			defer close(release)
			entered := make(chan struct{})
			handle := func(_ *RPCClient, _ RPCEnvelope) {
				close(entered)
				<-release
			}
			client := NewRPCClient(stdin, stdout, "", 1024, handle, nil)
			defer client.Close()

			received := make(chan rpcReply, 1)
			go func() {
				result, err := client.Call(t.Context(), "ping", nil)
				received <- rpcReply{result: result, err: err}
			}()
			var request RPCEnvelope
			if err := json.NewDecoder(input).Decode(&request); err != nil {
				t.Fatal(err)
			}

			writer := json.NewEncoder(output)
			if err := writer.Encode(RPCEnvelope{Method: "busy"}); err != nil {
				t.Fatal(err)
			}

			<-entered
			go func() {
				reply := RPCEnvelope{ID: request.ID, Result: json.RawMessage(`"ready"`)}
				if err := writer.Encode(reply); err != nil && !errors.Is(err, io.ErrClosedPipe) {
					t.Error(err)
				}
			}()
			synctest.Wait()
			select {
			case reply := <-received:
				if reply.err != nil || string(reply.result) != `"ready"` {
					t.Fatalf("unexpected reply %q %v", reply.result, reply.err)
				}
			default:
				t.Error("unrelated RPC reply stalled behind the blocked notification")
			}
		},
	)
}

func TestCallCancelsBlockedAndQueuedWrites(t *testing.T) {
	t.Parallel()
	synctest.Test(
		t,
		func(t *testing.T) {
			input, stdin := io.Pipe()
			stdout, output := io.Pipe()
			defer input.Close()
			defer output.Close()
			client := NewRPCClient(stdin, stdout, "", 1024, nil, nil)
			defer client.Close()

			start := func() (context.CancelFunc, <-chan error) {
				ctx, cancel := context.WithCancel(t.Context())
				result := make(chan error, 1)
				go func() {
					_, err := client.Call(ctx, "ping", nil)
					result <- err
				}()
				synctest.Wait()

				return cancel, result
			}

			stopFirst, first := start()
			defer stopFirst()
			// Consume one byte to leave an incomplete frame on the pipe.
			if _, err := input.Read(make([]byte, 1)); err != nil {
				t.Fatal(err)
			}

			stopSecond, second := start()
			defer stopSecond()

			checkCancel := func(label string, cancel context.CancelFunc, result <-chan error) {
				t.Helper()
				cancel()
				synctest.Wait()
				select {
				case err := <-result:
					if !errors.Is(err, context.Canceled) {
						t.Errorf("%s write returned %v", label, err)
					}
				default:
					t.Errorf("%s write ignored cancellation", label)
				}
			}

			checkCancel("queued", stopSecond, second)
			checkCancel("partial", stopFirst, first)
			select {
			case <-client.Done():
			default:
				t.Error("worker remained available after a partial write")
			}
		},
	)
}

func TestSubscriptionOverflowOnlyFailsSlowRequest(t *testing.T) {
	t.Parallel()
	synctest.Test(
		t,
		func(t *testing.T) {
			input, stdin := io.Pipe()
			stdout, output := io.Pipe()
			defer input.Close()
			defer output.Close()
			route := func(msg RPCEnvelope) string { return msg.Method }
			client := NewRPCClient(stdin, stdout, "", 1024, nil, route)
			defer client.Close()
			slow, err := client.Subscribe("slow")
			if err != nil {
				t.Fatal(err)
			}

			defer slow.Close()
			fast, err := client.Subscribe("fast")
			if err != nil {
				t.Fatal(err)
			}

			defer fast.Close()
			writer := json.NewEncoder(output)

			for range rpcEventLimit + 1 {
				if err := writer.Encode(RPCEnvelope{Method: "slow"}); err != nil {
					t.Fatal(err)
				}
			}

			if err := writer.Encode(RPCEnvelope{Method: "fast"}); err != nil {
				t.Fatal(err)
			}

			if msg := <-fast.Events(); msg.Method != "fast" {
				t.Fatal("unrelated request stalled")
			}

			if !errors.Is(slow.Err(), errRPCOverflow) {
				t.Fatalf("slow request got %v", slow.Err())
			}

			count := 0

			for range slow.Events() {
				count++
			}

			if count != rpcEventLimit {
				t.Fatalf("received only %d queued events", count)
			}
		},
	)
}
