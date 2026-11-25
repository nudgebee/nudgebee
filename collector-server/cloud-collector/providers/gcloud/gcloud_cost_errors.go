package gcloud

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"nudgebee/collector/cloud/providers"
	"nudgebee/collector/cloud/providers/gcloud/models"

	"cloud.google.com/go/bigquery"
	"google.golang.org/api/cloudresourcemanager/v3"
	"google.golang.org/api/googleapi"
)

// gcpCostError is a classified BigQuery billing failure. Its text is the
// plain-language reason alone, which is what the Spends error column shows,
// while the sentinel and the original error stay reachable via errors.Is/As.
type gcpCostError struct {
	message  string
	sentinel error
	cause    error
}

func (e *gcpCostError) Error() string { return e.message }

func (e *gcpCostError) Unwrap() []error { return []error{e.sentinel, e.cause} }

// bigQueryTransientReasons are BigQuery error reasons that mean "try again
// later". BigQuery reports quota and rate limits as 403, so the reason has to
// be checked before the status code.
var bigQueryTransientReasons = map[string]bool{
	"rateLimitExceeded":    true,
	"quotaExceeded":        true,
	"backendError":         true,
	"internalError":        true,
	"jobRateLimitExceeded": true,
}

// classifyGcpBillingError turns a failed BigQuery billing read into the error
// the spend sync acts on. Billing is optional, so a billing export the service
// account can't read must not mark the account disconnected while inventory,
// events and recommendations keep syncing with the same key:
//
//   - access denied or table/dataset not found: a steady state the user fixes
//     in GCP, wrapped in ErrCostNotConfigured (ACKed, account connected).
//   - throttling, server errors, or anything else BigQuery rejected: wrapped in
//     ErrCostFetchFailedCredentialOK (dead-lettered, account connected).
//
// A BigQuery denial looks the same whether the key lacks only billing access or
// has lost the project entirely, so probe tells them apart: it reads the
// account's project with the same key and returns that call's error. A probe
// denied by GCP returns the billing error unchanged, which disconnects the
// account; a probe that fails for another reason (network) is treated as
// transient, so one blip cannot disconnect an account.
//
// Errors that never reached BigQuery (a token that can't be minted, a network
// failure) and 401s are returned unchanged and still disconnect the account.
func classifyGcpBillingError(err error, config models.BillingConfig, projectID string, probe func() error) error {
	if err == nil {
		return nil
	}
	table := fmt.Sprintf("%s.%s.%s", config.ProjectID, config.DatasetID, config.TableID)

	code, reason, ok := bigQueryErrorCodeAndReason(err)
	if !ok || code == http.StatusUnauthorized {
		return err
	}

	if bigQueryTransientReasons[reason] || code == http.StatusTooManyRequests || code >= 500 {
		return &gcpCostError{
			message:  fmt.Sprintf("BigQuery was busy or unavailable while reading the billing export %s. The next sync retries.", table),
			sentinel: providers.ErrCostFetchFailedCredentialOK,
			cause:    err,
		}
	}

	if probe != nil {
		if probeErr := probe(); probeErr != nil {
			var gErr *googleapi.Error
			if errors.As(probeErr, &gErr) && (gErr.Code == http.StatusUnauthorized || gErr.Code == http.StatusForbidden || gErr.Code == http.StatusNotFound) {
				return fmt.Errorf("the service account can no longer read project %s (%v); billing read also failed: %w", projectID, probeErr, err)
			}
			return &gcpCostError{
				message:  fmt.Sprintf("Cost data could not be read from %s, and access to project %s could not be confirmed this run. The next sync retries.", table, projectID),
				sentinel: providers.ErrCostFetchFailedCredentialOK,
				cause:    err,
			}
		}
	}

	switch {
	case code == http.StatusForbidden || reason == "accessDenied":
		return &gcpCostError{
			message: fmt.Sprintf("The service account can't read the BigQuery billing export %s (access denied). "+
				"Grant it roles/bigquery.dataViewer on the dataset and roles/bigquery.jobUser on project %s to get cost data. "+
				"Inventory, events and recommendations keep syncing.", table, config.ProjectID),
			sentinel: providers.ErrCostNotConfigured,
			cause:    err,
		}
	case code == http.StatusNotFound || reason == "notFound":
		return &gcpCostError{
			message: fmt.Sprintf("The BigQuery billing export %s was not found. "+
				"Check the dataset and table in Edit Billing Config. Inventory, events and recommendations keep syncing.", table),
			sentinel: providers.ErrCostNotConfigured,
			cause:    err,
		}
	default:
		return &gcpCostError{
			message:  fmt.Sprintf("BigQuery could not read the billing export %s: %v", table, err),
			sentinel: providers.ErrCostFetchFailedCredentialOK,
			cause:    err,
		}
	}
}

// probeGcpProjectAccess checks that the account's key can still read its
// project. It is a package-level var so tests can substitute it.
var probeGcpProjectAccess = func(ctx providers.CloudProviderContext, account providers.Account) error {
	session, err := getGcloudSessionFromAccount(ctx, account)
	if err != nil {
		return err
	}
	probeCtx, cancel := context.WithTimeout(ctx.GetContext(), 10*time.Second)
	defer cancel()
	crm, err := cloudresourcemanager.NewService(probeCtx, session.Opts...)
	if err != nil {
		return err
	}
	_, err = crm.Projects.Get("projects/" + session.ProjectId).Context(probeCtx).Do()
	return err
}

// bigQueryErrorCodeAndReason extracts the HTTP status and BigQuery reason from
// an error that came back from the BigQuery API. ok is false when the error did
// not come from the API at all. A *bigquery.Error is a failed job, which only
// exists once the service account authenticated, so it reports code 0.
func bigQueryErrorCodeAndReason(err error) (code int, reason string, ok bool) {
	var gErr *googleapi.Error
	if errors.As(err, &gErr) {
		for _, item := range gErr.Errors {
			if item.Reason != "" {
				reason = item.Reason
				break
			}
		}
		return gErr.Code, reason, true
	}
	var bqErr *bigquery.Error
	if errors.As(err, &bqErr) {
		return 0, bqErr.Reason, true
	}
	return 0, "", false
}
