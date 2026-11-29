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
	errSupervisorConnectionType = errors.New(
		"supervisor control requires a *net.UnixConn connection",
	)
	errControlRequestOverLimit = errors.New("exceeds the limit of")
	errControlShortWrite       = errors.New(
		"the Unix socket did not write the full supervisor request",
	)
	errSupervisorRequestReject = errors.New("the supervisor rejected the request")
	errControlMessageTruncated = errors.New(
		"the Unix socket discarded part of the supervisor request control message",
	)
	errControlRequestEmptyBody = errors.New("the supervisor request body is empty")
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

		return controlResponse{}, fmt.Errorf(
			"the client could not connect to the supervisor: %w",
			err,
		)
	}
	defer conn.Close()

	unixConn, ok := conn.(*net.UnixConn)
	if !ok {
		return controlResponse{}, fmt.Errorf(
			"%w (connection type %T)",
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

		return controlResponse{}, fmt.Errorf(
			"the client could not decode the supervisor response: %w",
			err,
		)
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

		return nil, fmt.Errorf("the client could not encode the supervisor request: %w", err)
	}

	if len(payload) > int(maxControlRequestBytes) {
		return nil, fmt.Errorf(
			"the supervisor request payload of %d bytes %w %d bytes",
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
	// WriteMsgUnix can write only part of a request that exceeds the Unix socket's
	// send buffer. It sends the length prefix with the file descriptors, and Write
	// sends the JSON body. The uint64 conversion lets the mask use math.MaxUint32
	// on architectures with a 32-bit int.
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

		return fmt.Errorf("the client could not send the supervisor request header: %w", err)
	}

	if headerWritten != len(header) {
		return fmt.Errorf(
			"%w header (wrote %d of %d bytes)",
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

		return fmt.Errorf("the client could not send the supervisor request body: %w", err)
	}

	if written != len(payload) {
		return fmt.Errorf(
			"%w body (wrote %d of %d bytes)",
			errControlShortWrite,
			written,
			len(payload),
		)
	}

	return nil
}

func readControlRequest(conn *net.UnixConn) (controlRequest, []*os.File, error) {
	// ReadMsgUnix receives the file descriptors that the sender includes with the
	// length prefix.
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

		return controlRequest{}, nil, fmt.Errorf("reading the request header failed: %w", err)
	}

	if headerRead == 0 {
		return controlRequest{}, nil, fmt.Errorf(
			"reading the request header failed: %w",
			io.ErrUnexpectedEOF,
		)
	}

	files, err := filesFromUnixRights(oob[:oobn])
	if err != nil {
		return controlRequest{}, nil, err
	}

	// MSG_CTRUNC signals that the socket discarded control data. The supervisor
	// rejects the request because the worker could otherwise miss inherited
	// listeners.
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

			return controlRequest{}, nil, fmt.Errorf("reading the request header failed: %w", err)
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
			"the supervisor request body of %d bytes %w %d bytes",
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

		return controlRequest{}, nil, fmt.Errorf("reading the request body failed: %w", err)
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

		return controlRequest{}, nil, fmt.Errorf("decoding the supervisor request failed: %w", err)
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

		return nil, fmt.Errorf(
			"the supervisor could not parse the socket control messages: %w",
			err,
		)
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

			return nil, fmt.Errorf(
				"the supervisor could not parse file descriptors from the socket control message: %w",
				err,
			)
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
