SELECT json_array(
	provider, upstream, fingerprint, first_seen, last_seen, seen_count, method, path, url,
	request_headers, request_body, billing_attestation, request_features
) FROM drift_shapes ORDER BY id;
