package anthropic

import (
	"context"
	"strings"
)

const defaultNativeCCEntrypoint = "cli"

// applyNativeOAuthShape adds the OAuth billing header, system prompt prefix,
// and metadata.user_id to native /v1/messages requests when the caller did not
// supply them. Existing caller values are preserved without duplication.
func (c *Client) applyNativeOAuthShape(
	ctx context.Context,
	req *Request,
	flavor WireFlavor,
) {
	if c == nil || req == nil {
		return
	}

	cliVersion := resolveNativeCLIVersion(flavor.UserAgent, c.cfg.UserAgent, c.cfg.CCVersion)
	applyNativeSystemBlocks(req, cliVersion, c.cfg.CCEntrypoint, c.cfg.SystemPromptPrefix)
	c.applyNativeMetadata(ctx, req, cliVersion)
}

func resolveNativeCLIVersion(flavorUA, cfgUA, cfgVersion string) string {
	if version := VersionFromUserAgent(flavorUA); version != "" {
		return version
	}

	if version := VersionFromUserAgent(cfgUA); version != "" {
		return version
	}

	return strings.TrimSpace(cfgVersion)
}

func applyNativeSystemBlocks(
	req *Request,
	cliVersion string,
	cfgEntrypoint string,
	cfgPrefix string,
) {
	var leading []SystemBlock

	if cliVersion != "" && !hasBillingHeaderBlock(req.SystemBlocks, req.System) {
		entrypoint := strings.TrimSpace(cfgEntrypoint)
		if entrypoint == "" {
			entrypoint = defaultNativeCCEntrypoint
		}

		leading = append(
			leading,
			SystemBlock{
				Type:         string(wireBlockText),
				Text:         BuildAttributionHeader(cliVersion, entrypoint),
				CacheControl: nil,
			},
		)
	}

	if prefix := strings.TrimSpace(cfgPrefix); prefix != "" &&
		!hasSystemBlockText(req.SystemBlocks, req.System, prefix) {
		leading = append(
			leading,
			SystemBlock{
				Type:         string(wireBlockText),
				Text:         prefix,
				CacheControl: nil,
			},
		)
	}

	if len(leading) == 0 {
		return
	}

	existing := req.SystemBlocks
	if len(existing) == 0 && strings.TrimSpace(req.System) != "" {
		existing = []SystemBlock{
			{
				Type:         string(wireBlockText),
				Text:         req.System,
				CacheControl: nil,
			},
		}
		req.System = ""
	}

	combined := make([]SystemBlock, 0, len(leading)+len(existing))
	combined = append(combined, leading...)
	combined = append(combined, existing...)
	req.SystemBlocks = combined
}

func hasBillingHeaderBlock(blocks []SystemBlock, rawSystem string) bool {
	if strings.HasPrefix(strings.TrimSpace(rawSystem), billingHeaderLinePrefix) {
		return true
	}

	for _, block := range blocks {
		if strings.HasPrefix(strings.TrimSpace(block.Text), billingHeaderLinePrefix) {
			return true
		}
	}

	return false
}

func hasSystemBlockText(blocks []SystemBlock, rawSystem, needle string) bool {
	if strings.TrimSpace(rawSystem) == needle {
		return true
	}

	for _, block := range blocks {
		if strings.TrimSpace(block.Text) == needle {
			return true
		}
	}

	return false
}

func (c *Client) applyNativeMetadata(ctx context.Context, req *Request, cliVersion string) {
	if req.Metadata != nil && strings.TrimSpace(req.Metadata.UserID) != "" {
		return
	}

	accountUUID := ""
	if uuid, err := c.AccountID(ctx); err == nil {
		accountUUID = strings.TrimSpace(uuid)
	}

	if cliVersion == "" && accountUUID == "" {
		return
	}

	deviceID := ""
	if dev, err := DeviceID(); err == nil {
		deviceID = strings.TrimSpace(dev)
	}

	sessID := nativeSessionID(ctx, req)
	encoded := Identity{
		DeviceID:    deviceID,
		AccountUUID: accountUUID,
		SessionID:   sessID,
	}.EncodeUserID()
	if encoded == "" {
		return
	}

	req.Metadata = &RequestMetadata{UserID: encoded}
}

func nativeSessionID(ctx context.Context, req *Request) string {
	if req != nil && req.RequestHeaders != nil {
		if id := strings.TrimSpace(req.RequestHeaders.ClientRequestID); id != "" {
			return id
		}
	}

	return strings.TrimSpace(requestIDFromContext(ctx, sessionID))
}
