package service

import (
	"slices"

	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
)

const (
	usageBillingPathLocal              = "local"
	usageBillingPathUpstream           = "upstream"
	usageBillingPathOpenAI             = "billing-usage-openai"
	usageBillingPathOpenAIEstimated    = "billing-usage-openai-estimated"
	usageBillingPathAnthropic          = "billing-usage-anthropic"
	usageBillingPathAnthropicEstimated = "billing-usage-anthropic-estimated"
	usageBillingPathGemini             = "billing-usage-gemini"
	usageBillingPathGeminiEstimated    = "billing-usage-gemini-estimated"
)

func effectiveBillingUsage(usage *dto.Usage) *dto.Usage {
	billingUsage, ok := usageFromBillingUsage(usage)
	if !ok {
		return usage
	}
	native := &billingUsage.PromptTokensDetails
	if billingUsage.UsageSemantic != dto.BillingUsageSemanticOpenAI || native.CacheWriteTokensDetails != nil {
		return billingUsage
	}
	// Older relay sidecars can retain the authoritative write total while
	// omitting the retention split delivered in the outer Chat or Responses usage.
	writes := native.CacheCreationTokensTotal()
	if writes > 0 {
		for _, outer := range []*dto.InputTokenDetails{&usage.PromptTokensDetails, usage.InputTokensDetails} {
			if outer == nil || outer.CacheCreationTokensTotal() != writes || outer.CacheWriteTokensDetails == nil {
				continue
			}
			split := *outer.CacheWriteTokensDetails
			if split.TTL12hTokens >= 0 && split.TTL12hTokens <= writes && split.TTL30mTokens == writes-split.TTL12hTokens {
				native.CacheWriteTokensDetails = &split
				break
			}
		}
	}
	return billingUsage
}

// CacheWritesWaivedForGroup uses the group of the selected route, including after
// failover. An unset channel policy preserves upstream reporting for all groups.
func CacheWritesWaivedForGroup(info *relaycommon.RelayInfo) bool {
	if info == nil || info.ChannelMeta == nil || info.ChannelSetting.CacheWriteBillingGroups == nil {
		return false
	}
	return !slices.Contains(*info.ChannelSetting.CacheWriteBillingGroups, info.UsingGroup)
}

// OpenAI input includes cache writes. The listed groups use the model's
// configured write price. Other groups receive the eligible writes for free.
// Keep the measured input total for tier thresholds and consumption logs.
func groupBillingUsage(info *relaycommon.RelayInfo, usage *dto.Usage) (*dto.Usage, int, string) {
	if info == nil || info.ChannelMeta == nil || usage == nil {
		return usage, 0, ""
	}
	groups := info.ChannelSetting.CacheWriteBillingGroups
	writes := usage.PromptTokensDetails.CacheCreationTokensTotal()
	if groups == nil || writes == 0 ||
		usageSemanticFromUsage(info, usage) != dto.BillingUsageSemanticOpenAI ||
		isLegacyClaudeDerivedOpenAIUsage(info, usage) {
		return usage, 0, ""
	}
	if !CacheWritesWaivedForGroup(info) {
		return usage, 0, "model"
	}
	billable := *usage
	billable.PromptTokensDetails.CacheWriteTokensDetails = nil
	billable.PromptTokensDetails.CacheWriteTokens = 0
	billable.PromptTokensDetails.CachedCreationTokens = 0
	billable.ClaudeCacheCreation5mTokens = 0
	billable.ClaudeCacheCreation1hTokens = 0
	if usage.InputTokensDetails != nil {
		details := *usage.InputTokensDetails
		details.CacheWriteTokensDetails = nil
		details.CacheWriteTokens = 0
		details.CachedCreationTokens = 0
		billable.InputTokensDetails = &details
	}
	// Some upstreams report overlapping prefixes. Only uncached prompt
	// tokens can be waived, so cache reads retain their original price.
	cached := min(max(usage.PromptTokensDetails.CachedTokens, 0), max(usage.PromptTokens, 0))
	freeWrites := min(writes, max(usage.PromptTokens, 0)-cached)
	return &billable, freeWrites, "free"
}

func settleTieredCacheWriteUsage(info *relaycommon.RelayInfo, tokens billingexpr.TokenParams, freeWrites int) (bool, int, *billingexpr.TieredResult) {
	if freeWrites == 0 {
		return TryTieredSettle(info, tokens)
	}
	// Only the priced input changes. Context-length conditions still use the
	// complete input, and cached reads retain their configured price.
	tokens.P = max(0, tokens.P-float64(freeWrites))
	ok, quota, result := TryTieredSettle(info, tokens)
	if result != nil && result.BillingUnit == billingexpr.BillingUnitToken {
		result.BillingTokens = &tokens
	}
	return ok, quota, result
}

func usageBillingPathForLog(isLocalCountTokens bool, usage *dto.Usage) string {
	effectiveUsage, ok := usageFromBillingUsage(usage)
	if !ok {
		if isLocalCountTokens {
			return usageBillingPathLocal
		}
		return usageBillingPathUpstream
	}

	switch effectiveUsage.UsageSemantic {
	case dto.BillingUsageSemanticOpenAI:
		if usage.BillingUsage.Estimated {
			return usageBillingPathOpenAIEstimated
		}
		return usageBillingPathOpenAI
	case dto.BillingUsageSemanticAnthropic:
		if usage.BillingUsage.Estimated {
			return usageBillingPathAnthropicEstimated
		}
		return usageBillingPathAnthropic
	case dto.BillingUsageSemanticGemini:
		if usage.BillingUsage.Estimated {
			return usageBillingPathGeminiEstimated
		}
		return usageBillingPathGemini
	}

	return usageBillingPathUpstream
}

func appendUsageBillingPathForLog(other *model.LogOther, isLocalCountTokens bool, usage *dto.Usage) {
	if other == nil {
		return
	}
	other.SetAdmin("usage_billing_path", usageBillingPathForLog(isLocalCountTokens, usage))
}

func usageFromBillingUsage(usage *dto.Usage) (*dto.Usage, bool) {
	if usage == nil || usage.BillingUsage == nil {
		return nil, false
	}
	return usage.BillingUsage.CanonicalUsage()
}
