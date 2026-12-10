package proxy

import (
	"context"
	"net/http"
	"strings"

	"github.com/codex2api/auth"
	"github.com/codex2api/database"
	"github.com/codex2api/proxy/internal/jsonbody"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// An attempt can select a different account/group on retry.
type codexAttemptPolicy struct {
	identity        *PayloadRuleIdentity
	forceFastSource string
}

func (h *Handler) codexAttemptPolicy(c *gin.Context, base *PayloadRuleIdentity, account *auth.Account) codexAttemptPolicy {
	p := codexAttemptPolicy{identity: base.WithSelectedAccount(account, h.store)}
	if account != nil && !account.IsRelayStyle() {
		p.forceFastSource = h.selectedAccountForceFastSource(c, account)
	}
	return p
}

func (h *Handler) selectedAccountForceFastSource(c *gin.Context, account *auth.Account) string {
	if account == nil {
		return ""
	}
	key := apiKeyRowFromContext(c)
	// Passthrough continues to the next scope; it never vetoes Force Fast.
	switch {
	case key != nil && key.Limits.ForceFast:
		return "key"
	case h.store != nil && h.store.GroupsForceFast(account.GroupIDSnapshot()):
		return "group"
	case account.IsForceFast():
		return "account"
	}
	return ""
}

func (h *Handler) aeonRequestedServiceTier(c *gin.Context, account *auth.Account, rawBody []byte) string {
	return aeonRequestTier(rawBody, c.Request.Header, h.selectedAccountForceFastSource(c, account) != "")
}

// An empty tier is unspecified; "default" is an explicit opt-out, distinct
// from omission when continuing an existing thread.
func normalizeAeonServiceTier(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "priority", "fast":
		return "fast"
	case "flex":
		return "flex"
	case "ultrafast":
		return "ultrafast"
	case "default", "standard", "auto", "none", "off":
		return "default"
	default:
		return ""
	}
}

func aeonRequestTier(body []byte, headers http.Header, forced bool) string {
	if forced {
		return "fast"
	}
	root := gjson.ParseBytes(body)
	for _, field := range []string{"service_tier", "serviceTier", "speed"} {
		if value := root.Get(field); value.Exists() {
			if value.Type == gjson.Null {
				return "default"
			}
			return normalizeAeonServiceTier(value.Str)
		}
	}
	return normalizeAeonServiceTier(headers.Get("X-Codex-Service-Tier"))
}

func aeonWireServiceTier(tier string) string {
	if tier == "default" {
		return ""
	}
	return tier
}

func aeonUsageTiers(resp *http.Response) usageServiceTiers {
	actual := resp.Header.Get(aeonActualTierHeader)
	if body, ok := resp.Body.(*aeonStreamBody); ok {
		if final, ok := body.actual.Load().(string); ok {
			actual = final
		}
	}
	requested := resp.Header.Get(aeonRequestedTierHeader)
	tiers := resolveUsageServiceTiers(actual, requested)
	// Unlike the legacy Codex display fallback, ASB only displays what the
	// upstream confirmed. Billing still honors the configured tier policy.
	tiers.ServiceTier = actual
	return tiers
}

func recordAeonUsageTiers(c *gin.Context, entry *database.UsageLogInput, resp *http.Response) {
	if aeonDeliveryReplayed(resp) {
		c.Set("asb_replayed_delivery", true)
		return
	}
	if resp.StatusCode == http.StatusOK {
		state := resp.Header.Get("X-Aeon-Usage-State")
		var receipt *aeonReceipt
		switch b := resp.Body.(type) {
		case *aeonReceiptBody:
			c.Set("asb_usage_evidence", b.evidence)
			receipt = b.receipt
		case *aeonStreamBody:
			if evidence := b.evidence.Load(); evidence != nil {
				c.Set("asb_usage_evidence", evidence)
			}
			receipt = b.late.Load()
		}
		if receipt != nil {
			c.Set("asb_late_receipt", receipt)
		}
		if stream, ok := resp.Body.(*aeonStreamBody); ok {
			state, _ = stream.usageState.Load().(string)
		}
		if state == "reported" || state == "unreported" {
			c.Set("asb_usage_state", state)
		}
	}
	tiers := aeonUsageTiers(resp)
	entry.ServiceTier = tiers.ServiceTier
	entry.RequestedServiceTier = tiers.RequestedServiceTier
	entry.ActualServiceTier = tiers.ActualServiceTier
	entry.BillingServiceTier = tiers.BillingServiceTier
	c.Set("x-service-tier", tiers.ServiceTier)
}

func (p codexAttemptPolicy) forcesFast() bool {
	return p.forceFastSource != ""
}

type forcedFastKey struct{}

func (p codexAttemptPolicy) withContext(ctx context.Context) context.Context {
	ctx = WithPayloadRuleIdentity(ctx, p.identity)
	if p.forcesFast() {
		ctx = context.WithValue(ctx, forcedFastKey{}, true)
	}
	return ctx
}

func (p codexAttemptPolicy) requestedTier(body []byte, model string, headers http.Header) string {
	if p.forcesFast() {
		return "priority"
	}
	return EffectiveRequestedServiceTier(body, model, headers, p.identity)
}

func applyForcedFast(ctx context.Context, body []byte) []byte {
	if ctx.Value(forcedFastKey{}) == true {
		return jsonbody.SetString(body, "service_tier", "priority")
	}
	return body
}
