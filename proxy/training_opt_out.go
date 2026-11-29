package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"time"

	"github.com/codex2api/auth"
)

// Legacy compatibility only: this is not a public API.
const trainingOptOutURL = "https://chatgpt.com/backend-api/settings/account_user_setting?feature=training_allowed&value=false"
const trainingOptOutResponseLimit = 8 << 10

var (
	ErrTrainingOptOutEgress   = errors.New("account egress is unavailable")
	errTrainingOptOutUpstream = errors.New("upstream did not provide a trusted training opt-out receipt")
)

// SetTrainingOptOut submits a single write using the validated account identity.
func SetTrainingOptOut(ctx context.Context, store *auth.Store, account *auth.Account, token, workspace string) (string, error) {
	egress, proxyURL, err := trainingOptOutEgress(store, account)
	if err != nil {
		return "", err
	}
	transport, err := newTrainingOptOutTransport(proxyURL)
	if err != nil {
		return "", err
	}
	return submitTrainingOptOut(ctx, transport, egress, account, token, workspace)
}

func trainingOptOutEgress(store *auth.Store, account *auth.Account) (CodexEgress, string, error) {
	egress := ResolveCodexEgress(account, trainingOptOutURL, "")
	if egress.ViaResin() {
		// A concurrent Resin disable can leave the URL unchanged. Never send it directly.
		if egress.URL != trainingOptOutURL && store.AccountHasUsableEgress(account) {
			return egress, "", nil
		}
	} else if route, usable := store.ResolveUsableForwardProxyForAccount(account); usable && !IsResinEnabled() {
		return egress, route, nil
	}
	return CodexEgress{}, "", ErrTrainingOptOutEgress
}

func newTrainingOptOutTransport(proxyURL string) (*http.Transport, error) {
	// A fresh HTTP/1 connection avoids replay on a stale pooled connection or HTTP/2 stream.
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	transport := &http.Transport{
		Protocols:              protocols,
		DisableKeepAlives:      true,
		TLSHandshakeTimeout:    10 * time.Second,
		MaxResponseHeaderBytes: 32 << 10,
	}
	if err := auth.ConfigureTransportProxy(transport, proxyURL, nil); err != nil {
		return nil, ErrTrainingOptOutEgress
	}
	return transport, nil
}

func submitTrainingOptOut(ctx context.Context, transport http.RoundTripper, egress CodexEgress, account *auth.Account, token, workspace string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, egress.URL, nil)
	if err != nil || applyCodexMaintenanceHeaders(req, account) != nil {
		return "", errTrainingOptOutUpstream
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("ChatGPT-Account-ID", workspace)
	egress.ApplyHeaders(req.Header)
	client := &http.Client{Transport: transport, CheckRedirect: codexTelemetryRejectRedirect}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", errTrainingOptOutUpstream
	}
	defer resp.Body.Close()
	contentType := resp.Header.Get("Content-Type")
	mediaType, _, parseErr := mime.ParseMediaType(contentType)
	if (contentType != "" && parseErr != nil) || mediaType == "text/html" || resp.Header.Get("Cf-Mitigated") != "" {
		return "", errTrainingOptOutUpstream
	}
	switch resp.StatusCode {
	case http.StatusOK, http.StatusAccepted, http.StatusNoContent:
	default:
		return "", errTrainingOptOutUpstream
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, trainingOptOutResponseLimit+1))
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if err != nil || len(body) > trainingOptOutResponseLimit {
		return "", errTrainingOptOutUpstream
	}
	if resp.StatusCode != http.StatusOK && len(body) == 0 {
		return "submitted", nil // HTTP acknowledgement only; does not prove the setting is off.
	}
	var receipt bytes.Buffer
	if resp.StatusCode == http.StatusOK && mediaType == "application/json" && json.Compact(&receipt, body) == nil {
		switch receipt.String() {
		case `{"training_allowed":false}`:
			return "confirmed", nil
		case `{"success":true}`:
			return "submitted", nil
		}
	}
	return "", errTrainingOptOutUpstream
}
