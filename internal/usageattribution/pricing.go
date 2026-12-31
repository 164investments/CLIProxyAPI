package usageattribution

import (
	"math"
	"strings"
)

type modelRates struct {
	inputPerM         float64
	cacheWritePerM    float64
	cacheReadPerM     float64
	outputPerM        float64
	independentCached bool // Anthropic reports input_tokens exclusive of cache tokens.
}

func ratesForModel(provider, model string) modelRates {
	p := strings.ToLower(strings.TrimSpace(provider))
	m := strings.ToLower(strings.TrimSpace(model))

	if p == "claude" || strings.Contains(m, "claude") {
		switch {
		case strings.Contains(m, "opus"):
			return modelRates{15.0, 18.75, 1.50, 75.0, true}
		case strings.Contains(m, "haiku"):
			return modelRates{1.0, 1.25, 0.10, 5.0, true}
		default: // sonnet, fable, etc.
			return modelRates{3.0, 3.75, 0.30, 15.0, true}
		}
	}

	if p == "codex" || strings.Contains(m, "gpt") || strings.Contains(m, "o3") || strings.Contains(m, "o4") {
		switch {
		case strings.Contains(m, "mini") || strings.Contains(m, "nano") || strings.Contains(m, "sol") || strings.Contains(m, "luna") || strings.Contains(m, "terra"):
			return modelRates{0.60, 0.60, 0.06, 2.40, false}
		default: // astra, pro, flagship
			return modelRates{2.50, 2.50, 0.25, 10.0, false}
		}
	}

	if p == "antigravity" || p == "gemini" || strings.Contains(m, "gemini") {
		switch {
		case strings.Contains(m, "flash"):
			return modelRates{0.15, 0.15, 0.0375, 0.60, false}
		default: // neon, pro, hydrogen, carbon
			return modelRates{1.25, 1.25, 0.3125, 10.0, false}
		}
	}

	// Conservative fallback for unknown providers/models.
	return modelRates{2.0, 2.0, 0.20, 8.0, false}
}

// EstimateUSD computes API-equivalent USD cost for ranking quota consumption.
// It handles both exact cache splits and legacy records that only have
// InputTokens, OutputTokens, and TotalTokens.
func EstimateUSD(provider, model string, input, cacheRead, cacheCreation, output, total int64) float64 {
	r := ratesForModel(provider, model)
	if input < 0 {
		input = 0
	}
	if cacheRead < 0 {
		cacheRead = 0
	}
	if cacheCreation < 0 {
		cacheCreation = 0
	}
	if output < 0 {
		output = 0
	}
	if total < 0 {
		total = 0
	}

	var uncachedInput, readTokens, writeTokens int64
	if r.independentCached {
		uncachedInput = input
		readTokens = cacheRead
		writeTokens = cacheCreation
		// Legacy rows predate CacheReadTokens/CacheCreationTokens; infer cached
		// tokens from the gap between TotalTokens and Input+Output.
		if readTokens == 0 && writeTokens == 0 && total > input+output {
			readTokens = total - input - output
		}
	} else {
		readTokens = cacheRead
		writeTokens = cacheCreation
		uncachedInput = input - readTokens - writeTokens
		if uncachedInput < 0 {
			uncachedInput = 0
		}
	}

	const million = 1_000_000.0
	return (float64(uncachedInput)*r.inputPerM +
		float64(writeTokens)*r.cacheWritePerM +
		float64(readTokens)*r.cacheReadPerM +
		float64(output)*r.outputPerM) / million
}

// promptTokensForCacheRate returns (cacheRead, totalPrompt) only when explicit
// cache-split fields were recorded on the event, avoiding distortion from legacy rows.
func promptTokensForCacheRate(provider, model string, input, cacheRead, cacheCreation int64) (int64, int64, bool) {
	if cacheRead <= 0 && cacheCreation <= 0 {
		return 0, 0, false
	}
	r := ratesForModel(provider, model)
	if r.independentCached {
		prompt := input + cacheRead + cacheCreation
		if prompt <= 0 {
			return 0, 0, false
		}
		return cacheRead, prompt, true
	}
	prompt := input
	if sum := cacheRead + cacheCreation; sum > prompt {
		prompt = sum
	}
	if prompt <= 0 {
		return 0, 0, false
	}
	return cacheRead, prompt, true
}

func isOpusModel(model string) bool {
	return strings.Contains(strings.ToLower(model), "opus")
}

func round2(v float64) float64 {
	return math.Round(v*100) / 100
}

func round4(v float64) float64 {
	return math.Round(v*10000) / 10000
}
