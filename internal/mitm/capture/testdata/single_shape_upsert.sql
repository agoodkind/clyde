INSERT INTO drift_shapes (
	provider, upstream, fingerprint, first_seen, last_seen, seen_count, method, path, url,
	request_headers, request_body, billing_attestation, request_features
) VALUES (?, ?, ?, ?, ?, 1, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(upstream, fingerprint) DO UPDATE SET
	last_seen=MAX(drift_shapes.last_seen, excluded.last_seen),
	seen_count=drift_shapes.seen_count+1,
	request_body=CASE
		WHEN excluded.request_body != '' THEN excluded.request_body
		ELSE drift_shapes.request_body
	END,
	request_features=CASE
		WHEN excluded.request_features != '' THEN excluded.request_features
		ELSE drift_shapes.request_features
	END;
