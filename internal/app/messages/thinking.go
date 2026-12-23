package messages

import (
	"context"
	"log/slog"

	"github.com/d-kuro/kirocc/internal/anthropic"
	"github.com/d-kuro/kirocc/internal/kiroproto"
	"github.com/d-kuro/kirocc/internal/logging"
	"github.com/d-kuro/kirocc/internal/models"
)

// resolveThinking maps the request's thinking intent to the configuration the
// resolved Kiro model accepts, or nil when the field is omitted: the client
// expressed no intent, or the model's schema has no matching value. An explicit
// thinking.type wins over suffixThinking, the opt-in carried by the model name's
// [1m] suffix. "enabled" becomes "adaptive" because Kiro has no token budget.
func resolveThinking(ctx context.Context, kiroModel string, req *anthropic.Request, suffixThinking bool) *kiroproto.ThinkingConfig {
	var cfg kiroproto.ThinkingConfig
	switch {
	case req.IsThinkingDisabled():
		cfg.Type = models.ThinkingDisabled
	case req.IsThinkingEnabled():
		cfg.Type = models.ThinkingAdaptive
		cfg.Display = req.Thinking.Display
	case suffixThinking:
		cfg.Type = models.ThinkingAdaptive
	default:
		return nil
	}

	_, short := logging.TraceIDs(ctx)
	if !models.SupportsThinking(kiroModel, cfg.Type) {
		slog.DebugContext(ctx, "thinking type not supported by model, omitting",
			"trace_id", short, "model", kiroModel, "thinking_type", cfg.Type)
		return nil
	}
	switch cfg.Display {
	case "", anthropic.ThinkingDisplaySummarized, anthropic.ThinkingDisplayOmitted:
	default:
		slog.WarnContext(ctx, "thinking display not recognized, dropping",
			"trace_id", short, "model", kiroModel, "display", cfg.Display)
		cfg.Display = ""
	}
	return &cfg
}
