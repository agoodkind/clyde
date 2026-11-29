package daemonsupervisor

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"os"
	"syscall"
)

const (
	maxControlFileDescriptors = 256
	fileDescriptorBytes       = 4
)

var (
	errSupervisorConnectionType = errors.New("supervisor connection has type")
	errControlRequestOverLimit  = errors.New("exceeds limit")
	errControlShortWrite        = errors.New("short write")
	errSupervisorRequestReject  = errors.New("supervisor request rejected")
	errControlMessageTruncated  = errors.New("read supervisor request: control message truncated")
	errControlRequestEmptyBody  = errors.New("read supervisor request: empty body")
)

func sendControlRequest(
	ctx context.Context,
	socketPath string,
	req controlRequest,
	files []*os.File,
) (controlResponse, error) {
	deadlineCtx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()

	var dialer net.Dialer
	conn, err := dialer.DialContext(deadlineCtx, "unix", socketPath)
	if err != nil {
		slog.WarnContext(
			ctx,
			"daemon.supervisor.control.connect_failed",
			"concern",
			"process.daemon.lifecycle",
			"socket_path",
			socketPath,
			"err",
			err,
		)

		return controlResponse{}, fmt.Errorf("connect supervisor: %w", err)
	}
	defer conn.Close()

	unixConn, ok := conn.(*net.UnixConn)
	if !ok {
		return controlResponse{}, fmt.Errorf(
			"%w %T, want *net.UnixConn",
			errSupervisorConnectionType,
			conn,
		)
	}

	if deadline, ok := deadlineCtx.Deadline(); ok {
		_ = unixConn.SetDeadline(deadline)
	}

	payload, err := encodeControlRequest(ctx, req)
	if err != nil {
		return controlResponse{}, err
	}

	if err := writeControlFrame(ctx, unixConn, payload, files); err != nil {
		return controlResponse{}, err
	}

	var resp controlResponse
	if err := json.NewDecoder(bufio.NewReader(unixConn)).Decode(&resp); err != nil {
		slog.WarnContext(
			ctx,
			"daemon.supervisor.control.decode_response_failed",
			"concern",
			"process.daemon.lifecycle",
			"err",
			err,
		)

		return controlResponse{}, fmt.Errorf("decode supervisor response: %w", err)
	}

	if resp.Error != "" {
		return controlResponse{}, fmt.Errorf("%w: %s", errSupervisorRequestReject, resp.Error)
	}

	return resp, nil
}

func encodeControlRequest(ctx context.Context, req controlRequest) ([]byte, error) {
	payload, err := json.Marshal(req)
	if err != nil {
		slog.WarnContext(
			ctx,
			"daemon.supervisor.control.encode_request_failed",
			"concern",
			"process.daemon.lifecycle",
			"err",
			err,
		)

		return nil, fmt.Errorf("encode supervisor request: %w", err)
	}

	if len(payload) > int(maxControlRequestBytes) {
		return nil, fmt.Errorf(
			"supervisor request payload %d bytes %w %d",
			len(payload),
			errControlRequestOverLimit,
			maxControlRequestBytes,
		)
	}

	return payload, nil
}

func writeControlFrame(
	ctx context.Context,
	unixConn *net.UnixConn,
	payload []byte,
	files []*os.File,
) error {
	// Frame the request as a fixed length prefix followed by the JSON body. A
	// stream unix socket short-writes once a single message exceeds the send
	// buffer (about 8 KiB on macOS), so the body cannot ride one WriteMsgUnix.
	// The ancillary file descriptors must travel with the first write, so the
	// length prefix carries them and the body follows on a stream Write that
	// flushes every byte. Widen to uint64 before masking so the math.MaxUint32
	// constant does not overflow int on 32-bit architectures; the mask bounds
	// the value to 32 bits for the length prefix.
	// encodeControlRequest rejects a payload larger than maxControlRequestBytes
	// before writeControlFrame runs.
	var header [controlLengthPrefixBytes]byte
	binary.BigEndian.PutUint32(header[:], uint32(uint64(len(payload))&math.MaxUint32))
	descriptors := fileDescriptors(files)
	var rights []byte
	if len(descriptors) > 0 {
		rights = syscall.UnixRights(descriptors...)
	}

	headerWritten, _, err := unixConn.WriteMsgUnix(header[:], rights, nil)
	if err != nil {
		slog.WarnContext(
			ctx,
			"daemon.supervisor.control.send_request_failed",
			"concern",
			"process.daemon.lifecycle",
			"err",
			err,
		)

		return fmt.Errorf("send supervisor request header: %w", err)
	}

	if headerWritten != len(header) {
		return fmt.Errorf(
			"send supervisor request header: %w %d of %d bytes",
			errControlShortWrite,
			headerWritten,
			len(header),
		)
	}

	written, err := unixConn.Write(payload)
	if err != nil {
		slog.WarnContext(
			ctx,
			"daemon.supervisor.control.send_request_failed",
			"concern",
			"process.daemon.lifecycle",
			"err",
			err,
		)

		return fmt.Errorf("send supervisor request body: %w", err)
	}

	if written != len(payload) {
		return fmt.Errorf(
			"send supervisor request body: %w %d of %d bytes",
			errControlShortWrite,
			written,
			len(payload),
		)
	}

	return nil
}

func readControlRequest(conn *net.UnixConn) (controlRequest, []*os.File, error) {
	// The sender attaches the ancillary file descriptors to the length prefix,
	// so read the prefix with ReadMsgUnix to capture them, then read the exact
	// body length from the stream.
	var header [controlLengthPrefixBytes]byte
	oob := make([]byte, syscall.CmsgSpace(maxControlFileDescriptors*fileDescriptorBytes))
	headerRead, oobn, recvFlags, _, err := conn.ReadMsgUnix(header[:], oob)
	if err != nil {
		slog.Warn(
			"daemon.supervisor.reload_request.read_failed",
			"concern",
			"process.daemon.lifecycle",
			"err",
			err,
		)

		return controlRequest{}, nil, fmt.Errorf("read supervisor request header: %w", err)
	}

	if headerRead == 0 {
		return controlRequest{}, nil, fmt.Errorf(
			"read supervisor request header: %w",
			io.ErrUnexpectedEOF,
		)
	}

	files, err := filesFromUnixRights(oob[:oobn])
	if err != nil {
		return controlRequest{}, nil, err
	}

	// A truncated control message means the ancillary buffer was too small for
	// the sender's file descriptors, so the received set is incomplete. Reject
	// the request rather than spawn a worker missing inherited listeners.
	if recvFlags&syscall.MSG_CTRUNC != 0 {
		closeFiles(files)
		slog.Warn(
			"daemon.supervisor.reload_request.control_truncated",
			"concern",
			"process.daemon.lifecycle",
		)

		return controlRequest{}, nil, errControlMessageTruncated
	}

	if headerRead < len(header) {
		if _, err := io.ReadFull(conn, header[headerRead:]); err != nil {
			closeFiles(files)
			slog.Warn(
				"daemon.supervisor.reload_request.read_failed",
				"concern",
				"process.daemon.lifecycle",
				"err",
				err,
			)

			return controlRequest{}, nil, fmt.Errorf("read supervisor request header: %w", err)
		}
	}

	length := binary.BigEndian.Uint32(header[:])
	if length == 0 {
		closeFiles(files)

		return controlRequest{}, nil, errControlRequestEmptyBody
	}

	if length > maxControlRequestBytes {
		closeFiles(files)

		return controlRequest{}, nil, fmt.Errorf(
			"supervisor request body %d bytes %w %d",
			length,
			errControlRequestOverLimit,
			maxControlRequestBytes,
		)
	}

	body := make([]byte, length)
	if _, err := io.ReadFull(conn, body); err != nil {
		closeFiles(files)
		slog.Warn(
			"daemon.supervisor.reload_request.read_failed",
			"concern",
			"process.daemon.lifecycle",
			"err",
			err,
		)

		return controlRequest{}, nil, fmt.Errorf("read supervisor request body: %w", err)
	}

	var req controlRequest
	if err := json.Unmarshal(body, &req); err != nil {
		closeFiles(files)
		slog.Warn(
			"daemon.supervisor.reload_request.decode_failed",
			"concern",
			"process.daemon.lifecycle",
			"err",
			err,
		)

		return controlRequest{}, nil, fmt.Errorf("decode supervisor request: %w", err)
	}

	return req, files, nil
}

func filesFromUnixRights(oob []byte) ([]*os.File, error) {
	messages, err := syscall.ParseSocketControlMessage(oob)
	if err != nil {
		slog.Warn(
			"daemon.supervisor.reload_request.control_messages_failed",
			"concern",
			"process.daemon.lifecycle",
			"err",
			err,
		)

		return nil, fmt.Errorf("parse supervisor control messages: %w", err)
	}

	files := make([]*os.File, 0)

	for _, message := range messages {
		fds, err := syscall.ParseUnixRights(&message)
		if err != nil {
			if errors.Is(err, syscall.EINVAL) {
				continue
			}

			closeFiles(files)
			slog.Warn(
				"daemon.supervisor.reload_request.file_descriptors_failed",
				"concern",
				"process.daemon.lifecycle",
				"err",
				err,
			)

			return nil, fmt.Errorf("parse supervisor file descriptors: %w", err)
		}

		for _, fd := range fds {
			if fd < 0 {
				continue
			}

			files = append(files, os.NewFile(uintptr(fd), "daemon-supervisor-fd"))
		}
	}

	return files, nil
}

func writeControlError(conn *net.UnixConn, err error) {
	resp := controlResponse{
		PID:         0,
		Fingerprint: "",
		Error:       err.Error(),
	}
	if encodeErr := json.NewEncoder(conn).Encode(resp); encodeErr != nil {
		return
	}
}

func fileDescriptors(files []*os.File) []int {
	fds := make([]int, 0, len(files))
	maxInt := uintptr(^uint(0) >> 1)

	for _, file := range files {
		if file == nil {
			continue
		}

		fd := file.Fd()
		if fd > maxInt {
			continue
		}

		fds = append(fds, int(fd))
	}

	return fds
}
