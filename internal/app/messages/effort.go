package messages

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/d-kuro/kirocc/internal/anthropic"
	"github.com/d-kuro/kirocc/internal/logging"
	"github.com/d-kuro/kirocc/internal/models"
)

// formatContextWindow renders a context window size as a human label like
// "200k" or "1M" for log output.
func formatContextWindow(size int) string {
	if size >= 1_000_000 {
		return fmt.Sprintf("%dM", size/1_000_000)
	}
	return fmt.Sprintf("%dk", size/1000)
}

// resolveEffort maps the request's output_config.effort to a level the resolved
// Kiro model accepts, or "" when none is sent and the backend applies the
// model's own default.
//
// A recognized effort is validated against the model's enum (xhigh on a 4-value
// model clamps to max). An unrecognized one, or any effort on a model without
// effort support, is dropped: the client asked for something specific that we
// couldn't honor, so we don't silently substitute a guess.
//
// GPT 5.6 (reasoning style) has no thinking field, so there an explicit
// thinking.type "disabled" becomes effort "none" and wins over the requested
// effort. Claude models carry the opt-out in thinking; see resolveThinking.
func resolveEffort(ctx context.Context, kiroModel string, req *anthropic.Request) string {
	if models.IsReasoningModel(kiroModel) && req.IsThinkingDisabled() {
		return models.ResolveEffort(kiroModel, models.EffortNone)
	}

	requested := req.Effort()
	resolved := models.ResolveEffort(kiroModel, requested)
	if resolved != requested {
		_, short := logging.TraceIDs(ctx)
		switch resolved {
		case "":
			slog.WarnContext(ctx, "effort not honored, dropping",
				"trace_id", short, "model", kiroModel, "requested_effort", requested)
		default:
			slog.WarnContext(ctx, "requested effort not supported by model, downgrading",
				"trace_id", short, "model", kiroModel, "requested_effort", requested, "effort", resolved)
		}
	}
	return resolved
}
