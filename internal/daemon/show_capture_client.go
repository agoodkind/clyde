package daemon

import (
	"context"
	"errors"

	clydev1 "goodkind.io/clyde/api/clyde/v1"
	"goodkind.io/clyde/internal/mitmshow"
)

var errLegacyShowCaptureResponse = errors.New(
	"the daemon returned an older text-only ShowCapture response. " +
		"Deploy a daemon binary that matches the Clyde CLI version",
)

// ShowCapture returns log entries and captured exchanges that match a request
// ID.
//
// The daemon can use the matching records to find and look up a related
// upstream request ID.
//
//	output, err := ShowCapture(ctx, requestID)
//	if err != nil {
//		return err
//	}
//	fmt.Println(output.Query, len(output.Passes))
func ShowCapture(ctx context.Context, requestID string) (mitmshow.ShowOutput, error) {
	client, err := connectDaemon(ctx)
	if err != nil {
		return mitmshow.ShowOutput{}, err
	}

	defer func() { _ = client.conn.Close() }()

	rpcCtx, cancel := context.WithTimeout(ctx, queryClientRPCTimeout)
	defer cancel()
	resp, err := client.rpc.ShowCapture(rpcCtx, &clydev1.ShowCaptureRequest{Id: requestID})
	if err != nil {
		return mitmshow.ShowOutput{}, daemonRPCError(rpcCtx, "show capture", err)
	}

	if len(resp.GetPasses()) == 0 && legacyShowCaptureOutput(resp) != "" {
		return mitmshow.ShowOutput{}, errLegacyShowCaptureResponse
	}

	return showCaptureOutputFromProto(resp), nil
}

func showCaptureOutputFromProto(resp *clydev1.ShowCaptureResponse) mitmshow.ShowOutput {
	return mitmshow.ShowOutput{
		Query:       resp.GetQuery(),
		Kind:        mitmshow.IDKind(resp.GetKind()),
		Correlation: showCaptureCorrelationFromProto(resp.GetCorrelation()),
		Passes:      showCapturePassesFromProto(resp.GetPasses()),
	}
}

func legacyShowCaptureOutput(resp *clydev1.ShowCaptureResponse) string {
	if resp == nil {
		return ""
	}

	message := resp.ProtoReflect()
	field := message.Descriptor().Fields().ByName("output")
	if field == nil {
		return ""
	}

	return message.Get(field).String()
}

func showCaptureCorrelationFromProto(wire *clydev1.ShowCaptureCorrelation) mitmshow.Correlation {
	if wire == nil {
		return mitmshow.Correlation{
			ClydeRequestID:    "",
			CursorRequestID:   "",
			UpstreamRequestID: "",
			TraceID:           "",
		}
	}

	return mitmshow.Correlation{
		ClydeRequestID:    wire.GetClydeRequestId(),
		CursorRequestID:   wire.GetCursorRequestId(),
		UpstreamRequestID: wire.GetUpstreamRequestId(),
		TraceID:           wire.GetTraceId(),
	}
}

func showCapturePassesFromProto(wirePasses []*clydev1.ShowCapturePass) []mitmshow.LookupPass {
	passes := make([]mitmshow.LookupPass, 0, len(wirePasses))
	for _, wire := range wirePasses {
		passes = append(
			passes,
			mitmshow.LookupPass{
				ID:       wire.GetId(),
				Sections: showCaptureSectionsFromProto(wire.GetSections()),
				Capture:  showCaptureRowsFromProto(wire.GetCapture()),
				Found:    showCaptureCorrelationFromProto(wire.GetFound()),
			},
		)
	}

	return passes
}

func showCaptureSectionsFromProto(wireSections []*clydev1.ShowCaptureSection) []mitmshow.Section {
	sections := make([]mitmshow.Section, 0, len(wireSections))
	for _, wire := range wireSections {
		sections = append(
			sections,
			mitmshow.Section{
				Source:  wire.GetSource(),
				Path:    wire.GetPath(),
				Matches: wire.GetMatches(),
			},
		)
	}

	return sections
}

func showCaptureRowsFromProto(wire *clydev1.ShowCaptureRows) mitmshow.CaptureSection {
	if wire == nil {
		return mitmshow.CaptureSection{
			Source: "",
			Path:   "",
			Rows:   nil,
		}
	}

	rows := make([]mitmshow.CaptureRow, 0, len(wire.GetRows()))
	for _, item := range wire.GetRows() {
		rows = append(
			rows,
			mitmshow.CaptureRow{
				Timestamp:         item.GetTs(),
				Client:            item.GetClient(),
				Provider:          item.GetProvider(),
				Concern:           item.GetConcern(),
				Host:              item.GetHost(),
				Method:            item.GetMethod(),
				Path:              item.GetPath(),
				Status:            int(item.GetStatus()),
				RequestID:         item.GetRequestId(),
				UpstreamRequestID: item.GetUpstreamRequestId(),
				SessionID:         item.GetSessionId(),
				TraceID:           item.GetTraceId(),
			},
		)
	}

	return mitmshow.CaptureSection{
		Source: wire.GetSource(),
		Path:   wire.GetPath(),
		Rows:   rows,
	}
}
