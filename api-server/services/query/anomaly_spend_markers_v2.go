package query

// SpendAnomalyMarkersDef lists the spend anomalies the Spend tab marks: one row
// per anomaly that is open, or that a person marked expected in the last 14
// days, while detection has too few days at the new level to catch a further
// rise. A stale anomaly (its account stopped billing) and an
// account anomaly its services explain are left out: the first has no spend to
// mark, and the second's services carry the marker.
//
// event_id is the anomaly's event, found by the fingerprint the detector gives
// it (spendAnomalyFingerprint in the anomoly package). A test there pins the
// two together; an anomaly without an event comes back with a null event_id.
const SpendAnomalyMarkersDef = `(
	SELECT a.id, a.tenant, a.account_id, a.anomaly_type, a.name,
		CASE WHEN a.anomaly_status = 'RESOLVED' THEN 'expected' ELSE 'anomaly' END AS marker,
		a.reference_value->>'start_date' AS start_date,
		a.reference_value->>'accepted_at' AS accepted_at,
		a.reference_value->>'accept_reason' AS accept_reason,
		e.id AS event_id
	FROM anomaly a
	LEFT JOIN LATERAL (
		SELECT ev.id FROM events ev
		WHERE ev.cloud_account_id = a.account_id AND ev.tenant = a.tenant
		  AND ev.fingerprint = 'spend-anomaly-' || a.account_id::text || '-' || a.anomaly_type || '-' || a.name
		ORDER BY ev.updated_at DESC
		LIMIT 1
	) e ON true
	WHERE a.anomaly_type IN ('CloudSpendAccount', 'CloudSpendService')
	  AND COALESCE(a.reference_value->>'event_suppressed', 'false') <> 'true'
	  AND (
		a.anomaly_status = 'OPEN'
		OR (a.anomaly_status = 'RESOLVED' AND a.reference_value->>'resolution' = 'accepted'
			AND CASE WHEN a.reference_value->>'accepted_at' ~ '^[0-9]{4}-[0-9]{2}-[0-9]{2}'
				THEN (a.reference_value->>'accepted_at')::timestamptz END >= now() - INTERVAL '14 days')
	  )
) AS spend_anomaly_markers`
