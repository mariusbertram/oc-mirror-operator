package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/mariusbertram/oc-mirror-operator/pkg/oclog"
)

const (
	// StatusAttempts is how often a status report is sent before the
	// worker gives up on it.
	StatusAttempts = 3
	// StatusRetryDelay is the pause between two status report attempts.
	StatusRetryDelay = 2 * time.Second
	// StatusTimeout bounds one status report request.
	StatusTimeout = 10 * time.Second
	// ShouldMirrorTimeout bounds one /should-mirror request; on timeout the
	// worker mirrors the image anyway.
	ShouldMirrorTimeout = 5 * time.Second
)

// StatusRequest is the body of a worker's POST /status report.
type StatusRequest struct {
	PodName     string `json:"podName"`
	Destination string `json:"destination"`
	// Source is the source the result is for. The manager ignores a result
	// whose source the destination no longer has (the ImageSet changed the
	// image behind the destination while the copy ran).
	Source string `json:"source,omitempty"`
	Digest string `json:"digest"`
	Error  string `json:"error,omitempty"`
	// Reconcile marks the result of an architecture reconcile of an image
	// that is already mirrored (see BatchItem.Backfill/PruneRetain). The
	// manager keeps such an image Mirrored even when the reconcile failed.
	Reconcile bool `json:"reconcile,omitempty"`
	// Architectures is the architecture selection the image was mirrored
	// with (BatchItem.Architectures); empty means all.
	Architectures []string `json:"architectures,omitempty"`
	// PruneRetain is set when a reconcile pruned the image: the retain set
	// it pruned to. Architectures of the image outside Architectures but in
	// PruneRetain were kept for other images of the repository and may still
	// be at the destination.
	PruneRetain []string `json:"pruneRetain,omitempty"`
}

// StatusClient talks to the manager's worker status API.
type StatusClient struct {
	// ManagerURL is the manager's status API base URL. Empty disables
	// reporting, and ShouldMirror always answers true.
	ManagerURL string
	PodName    string
	Token      string
	// RetryDelay is the pause between report attempts.
	RetryDelay time.Duration
}

// StatusClientFromEnv returns a StatusClient configured from MANAGER_URL,
// POD_NAME and WORKER_TOKEN, as set on worker pods by the manager.
func StatusClientFromEnv() *StatusClient {
	return &StatusClient{
		ManagerURL: os.Getenv("MANAGER_URL"),
		PodName:    os.Getenv("POD_NAME"),
		Token:      os.Getenv("WORKER_TOKEN"),
		RetryDelay: StatusRetryDelay,
	}
}

// Report sends one image result to the manager, retrying up to
// StatusAttempts times so transient network blips don't lose it. The
// manager's handler is idempotent, so a duplicate delivery is harmless.
func (s *StatusClient) Report(ctx context.Context, dest, digest, errMsg string) {
	s.ReportResult(ctx, StatusRequest{Destination: dest, Digest: digest, Error: errMsg})
}

// ReportResult is Report for a full StatusRequest; PodName is filled in.
func (s *StatusClient) ReportResult(ctx context.Context, req StatusRequest) {
	if s == nil || s.ManagerURL == "" || s.PodName == "" {
		return
	}
	dest := req.Destination
	req.PodName = s.PodName
	body, err := json.Marshal(req)
	if err != nil {
		oclog.Printf("Failed to marshal status request: %v\n", err)
		return
	}

	httpClient := &http.Client{Timeout: StatusTimeout}
	for attempt := 1; attempt <= StatusAttempts; attempt++ {
		if attempt > 1 {
			time.Sleep(s.RetryDelay)
		}
		httpReq, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, s.ManagerURL+"/status", bytes.NewReader(body))
		if reqErr != nil {
			oclog.Printf("Failed to build status request: %v\n", reqErr)
			return
		}
		httpReq.Header.Set("Content-Type", "application/json")
		httpReq.Header.Set("Authorization", "Bearer "+s.Token)
		resp, doErr := httpClient.Do(httpReq)
		if doErr != nil {
			oclog.Printf("Status callback attempt %d/%d failed: %v\n", attempt, StatusAttempts, doErr)
			continue
		}
		_ = resp.Body.Close()
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return
		}
		oclog.Printf("Status callback attempt %d/%d: HTTP %d\n", attempt, StatusAttempts, resp.StatusCode)
	}
	oclog.Printf("Failed to report status to manager after %d attempts for %s\n", StatusAttempts, dest)
}

// ShouldMirror asks the manager whether dest is still required. It returns
// false only on 410 Gone. On any error (manager unreachable, no manager
// configured) it returns true: an unneeded mirror is preferable to skipping
// a still-required image.
func (s *StatusClient) ShouldMirror(ctx context.Context, dest string) bool {
	return s.shouldMirror(ctx, dest, false)
}

// ShouldReconcile is ShouldMirror for an architecture reconcile of an image
// that is already mirrored: the manager answers 410 once the image is no
// longer Mirrored (a regular mirror takes over) or no longer required.
func (s *StatusClient) ShouldReconcile(ctx context.Context, dest string) bool {
	return s.shouldMirror(ctx, dest, true)
}

// ConfirmPrune asks the manager, right before deleting anything, whether
// deleting dest's children outside retain is still allowed by the current
// cleanup policy and the architectures its repository needs. Unlike
// ShouldMirror it fails closed: only an explicit 200 allows the deletion.
func (s *StatusClient) ConfirmPrune(ctx context.Context, dest string, retain []string) bool {
	if s == nil || s.ManagerURL == "" {
		return false
	}
	reqCtx, cancel := context.WithTimeout(ctx, ShouldMirrorTimeout)
	defer cancel()
	u := s.ManagerURL + "/should-mirror?reconcile=1&dest=" + url.QueryEscape(dest) +
		"&prune=" + url.QueryEscape(strings.Join(retain, ","))
	httpReq, err := http.NewRequestWithContext(reqCtx, http.MethodGet, u, nil)
	if err != nil {
		return false
	}
	httpReq.Header.Set("Authorization", "Bearer "+s.Token)
	resp, err := (&http.Client{Timeout: ShouldMirrorTimeout}).Do(httpReq)
	if err != nil {
		oclog.Printf("Failed to confirm prune of %s: %v (not pruning)\n", dest, err)
		return false
	}
	_ = resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func (s *StatusClient) shouldMirror(ctx context.Context, dest string, reconcile bool) bool {
	if s == nil || s.ManagerURL == "" {
		return true
	}
	reqCtx, cancel := context.WithTimeout(ctx, ShouldMirrorTimeout)
	defer cancel()
	u := s.ManagerURL + "/should-mirror?dest=" + url.QueryEscape(dest)
	if reconcile {
		u += "&reconcile=1"
	}
	httpReq, err := http.NewRequestWithContext(reqCtx, http.MethodGet, u, nil)
	if err != nil {
		return true
	}
	httpReq.Header.Set("Authorization", "Bearer "+s.Token)
	resp, err := (&http.Client{Timeout: ShouldMirrorTimeout}).Do(httpReq)
	if err != nil {
		oclog.Printf("Failed to query /should-mirror for %s: %v (proceeding)\n", dest, err)
		return true
	}
	defer func() { _ = resp.Body.Close() }()
	return resp.StatusCode != http.StatusGone
}
