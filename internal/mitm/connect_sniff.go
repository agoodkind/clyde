package mitm

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"os"
	"sync"
	"time"

	"goodkind.io/clyde/internal/clock"
)

type unclaimedConnectStart struct {
	clientPrefix   []byte
	upstreamPrefix []byte
	upstream       net.Conn
	interceptTLS   bool
}

type connectByteRead struct {
	value byte
	ok    bool
	err   error
}

type connectDialRead struct {
	conn net.Conn
	err  error
}

type pendingConnectRead struct {
	mu      sync.Mutex
	conn    net.Conn
	stopped bool
	readCh  chan connectByteRead
}

func (pending *pendingConnectRead) results() <-chan connectByteRead {
	if pending == nil {
		return nil
	}

	return pending.readCh
}

func (pending *pendingConnectRead) readFirstByte(timeout time.Duration) connectByteRead {
	pending.mu.Lock()
	if pending.stopped {
		pending.mu.Unlock()
		return connectByteRead{value: 0, ok: false, err: os.ErrDeadlineExceeded}
	}

	if err := pending.conn.SetReadDeadline(clock.Now().Add(timeout)); err != nil {
		pending.mu.Unlock()
		return connectByteRead{value: 0, ok: false, err: err}
	}

	pending.mu.Unlock()

	var firstByte [1]byte
	readCount, readErr := pending.conn.Read(firstByte[:])

	// Clear the deadline regardless of the read result. If clearing fails the
	// connection is left with an active deadline that would spuriously time out
	// later reads (the TLS handshake or the splice), so treat that as a read
	// failure even when a byte arrived rather than hand back a broken conn.
	pending.mu.Lock()
	clearErr := pending.conn.SetReadDeadline(time.Time{})
	pending.mu.Unlock()
	if clearErr != nil {
		return connectByteRead{value: 0, ok: false, err: clearErr}
	}

	if readCount == 0 {
		return connectByteRead{value: 0, ok: false, err: readErr}
	}

	return connectByteRead{value: firstByte[0], ok: true, err: nil}
}

func (p *Proxy) classifyUnclaimedConnectStart(
	ctx context.Context,
	clientConn net.Conn,
	cleanTarget string,
) (unclaimedConnectStart, bool) {
	clientPending := p.startConnectByteRead(ctx, clientConn)

	dialCtx, cancelDial := context.WithTimeout(ctx, 30*time.Second)
	defer cancelDial()
	dialCh := p.startConnectDial(ctx, dialCtx, cleanTarget)

	var upstream net.Conn
	var upstreamPending *pendingConnectRead
	var dialErr error

	for {
		select {
		case clientRead := <-clientPending.results():
			return p.unclaimedStartFromClientRead(
				ctx,
				clientStartInput{
					clientRead:      clientRead,
					upstream:        upstream,
					upstreamPending: upstreamPending,
					dialCh:          dialCh,
					cancelDial:      cancelDial,
					target:          cleanTarget,
					dialErr:         dialErr,
				},
			)
		case dialRead := <-dialCh:
			dialCh = nil
			if dialRead.err != nil {
				dialErr = dialRead.err
				continue
			}

			upstream = dialRead.conn
			upstreamPending = p.startConnectByteRead(ctx, upstream)
		case upstreamRead := <-upstreamPending.results():
			return p.unclaimedStartFromUpstreamRead(
				ctx,
				clientPending,
				upstream,
				upstreamRead,
				dialErr,
				cleanTarget,
			)
		}
	}
}

type clientStartInput struct {
	clientRead      connectByteRead
	upstream        net.Conn
	upstreamPending *pendingConnectRead
	dialCh          <-chan connectDialRead
	cancelDial      context.CancelFunc
	target          string
	dialErr         error
}

func (p *Proxy) unclaimedStartFromClientRead(
	ctx context.Context,
	input clientStartInput,
) (unclaimedConnectStart, bool) {
	if !input.clientRead.ok {
		p.logConnectSniffReadFailure(ctx, input.target, input.clientRead.err)
		p.logConnectDialFailure(ctx, input.target, input.dialErr)
		closeConnectUpstream(input.upstream)
		cleanupPendingConnectDial(ctx, p.log, input.dialCh, input.cancelDial)

		return emptyUnclaimedConnectStart(), false
	}

	clientPrefix := []byte{input.clientRead.value}
	if input.clientRead.value == transparentTLSHandshakeRecord {
		closeConnectUpstream(input.upstream)
		cleanupPendingConnectDial(ctx, p.log, input.dialCh, input.cancelDial)

		return unclaimedConnectStart{
			clientPrefix:   clientPrefix,
			upstreamPrefix: nil,
			upstream:       nil,
			interceptTLS:   true,
		}, true
	}

	upstreamRead := stopPendingConnectRead(input.upstreamPending)
	upstreamPrefix := connectBytePrefix(upstreamRead)
	upstream := input.upstream
	if upstream == nil {
		dialRead, ok := waitForConnectDial(input.dialCh, input.cancelDial)
		if !ok {
			p.logConnectDialFailure(ctx, input.target, input.dialErr)
			return emptyUnclaimedConnectStart(), false
		}

		if dialRead.err != nil {
			p.logConnectDialFailure(ctx, input.target, dialRead.err)
			return emptyUnclaimedConnectStart(), false
		}

		upstream = dialRead.conn
	}

	return unclaimedConnectStart{
		clientPrefix:   clientPrefix,
		upstreamPrefix: upstreamPrefix,
		upstream:       upstream,
		interceptTLS:   false,
	}, true
}

func (p *Proxy) unclaimedStartFromUpstreamRead(
	ctx context.Context,
	clientPending *pendingConnectRead,
	upstream net.Conn,
	upstreamRead connectByteRead,
	dialErr error,
	target string,
) (unclaimedConnectStart, bool) {
	clientRead := stopPendingConnectRead(clientPending)
	if clientRead.ok && clientRead.value == transparentTLSHandshakeRecord {
		closeConnectUpstream(upstream)

		return unclaimedConnectStart{
			clientPrefix:   []byte{clientRead.value},
			upstreamPrefix: nil,
			upstream:       nil,
			interceptTLS:   true,
		}, true
	}

	if upstream == nil {
		p.logConnectDialFailure(ctx, target, dialErr)
		return emptyUnclaimedConnectStart(), false
	}

	clientPrefix := connectBytePrefix(clientRead)
	upstreamPrefix := connectBytePrefix(upstreamRead)
	if len(clientPrefix) == 0 && len(upstreamPrefix) == 0 {
		p.logConnectSniffReadFailure(ctx, target, upstreamRead.err)
		closeConnectUpstream(upstream)

		return emptyUnclaimedConnectStart(), false
	}

	return unclaimedConnectStart{
		clientPrefix:   clientPrefix,
		upstreamPrefix: upstreamPrefix,
		upstream:       upstream,
		interceptTLS:   false,
	}, true
}

func (p *Proxy) startConnectByteRead(ctx context.Context, conn net.Conn) *pendingConnectRead {
	pending := &pendingConnectRead{
		mu:      sync.Mutex{},
		conn:    conn,
		stopped: false,
		readCh:  make(chan connectByteRead, 1),
	}
	go func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				err := fmt.Errorf("connect byte read panic: %v", recovered)
				p.log.ErrorContext(
					ctx,
					"mitm.connect.sniff_read_panicked",
					"concern",
					"providers.mitm.errors",
					"err",
					err,
				)
				pending.readCh <- connectByteRead{value: 0, ok: false, err: err}
			}
		}()
		pending.readCh <- pending.readFirstByte(transparentSniffTimeout)
	}()

	return pending
}

func (p *Proxy) startConnectDial(
	ctx context.Context,
	dialCtx context.Context,
	target string,
) <-chan connectDialRead {
	dialCh := make(chan connectDialRead, 1)
	go func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				err := fmt.Errorf("connect dial panic: %v", recovered)
				p.log.ErrorContext(
					ctx,
					"mitm.connect.upstream_dial_panicked",
					"concern",
					"providers.mitm.errors",
					"target",
					target,
					"err",
					err,
				)
				dialCh <- connectDialRead{conn: nil, err: err}
			}
		}()
		upstream, err := new(net.Dialer).DialContext(dialCtx, "tcp", target)
		dialCh <- connectDialRead{conn: upstream, err: err}
	}()

	return dialCh
}

func (p *Proxy) logConnectSniffReadFailure(ctx context.Context, target string, err error) {
	if err == nil {
		return
	}

	p.log.DebugContext(
		ctx,
		"mitm.connect.sniff_read_failed",
		"concern",
		"providers.mitm.errors",
		"target",
		target,
		"err",
		err,
	)
}

func (p *Proxy) logConnectDialFailure(ctx context.Context, target string, err error) {
	if err == nil {
		return
	}

	p.log.WarnContext(
		ctx,
		"mitm.connect.upstream_dial_failed",
		"concern",
		"providers.mitm.errors",
		"target",
		target,
		"err",
		err,
	)
}

func connectBytePrefix(read connectByteRead) []byte {
	if !read.ok {
		return nil
	}

	return []byte{read.value}
}

func closeConnectUpstream(upstream net.Conn) {
	if upstream != nil {
		_ = upstream.Close()
	}
}

func cleanupPendingConnectDial(
	ctx context.Context,
	log *slog.Logger,
	dialCh <-chan connectDialRead,
	cancelDial context.CancelFunc,
) {
	if dialCh == nil {
		return
	}

	cancelDial()
	go func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				err := fmt.Errorf("connect dial cleanup panic: %v", recovered)
				log.ErrorContext(
					ctx,
					"mitm.connect.upstream_dial_cleanup_panicked",
					"concern",
					"providers.mitm.errors",
					"err",
					err,
				)
			}
		}()
		dialRead := <-dialCh
		closeConnectUpstream(dialRead.conn)
	}()
}

func waitForConnectDial(
	dialCh <-chan connectDialRead,
	cancelDial context.CancelFunc,
) (connectDialRead, bool) {
	if dialCh == nil {
		return connectDialRead{conn: nil, err: nil}, false
	}

	defer cancelDial()

	return <-dialCh, true
}

func stopPendingConnectRead(pending *pendingConnectRead) connectByteRead {
	if pending == nil {
		return connectByteRead{value: 0, ok: false, err: nil}
	}

	// Mark stopped and expire the deadline under the mutex so a goroutine that
	// has not yet entered readFirstByte cannot overwrite the expired deadline
	// with a fresh sniff timeout. Collect the result, then clear the deadline so
	// the connection is usable for the splice or terminated TLS handshake that
	// follows.
	pending.mu.Lock()
	pending.stopped = true
	_ = pending.conn.SetReadDeadline(clock.Now())
	pending.mu.Unlock()

	read := <-pending.readCh

	pending.mu.Lock()
	_ = pending.conn.SetReadDeadline(time.Time{})
	pending.mu.Unlock()

	return read
}

func emptyUnclaimedConnectStart() unclaimedConnectStart {
	return unclaimedConnectStart{
		clientPrefix:   nil,
		upstreamPrefix: nil,
		upstream:       nil,
		interceptTLS:   false,
	}
}
