package respconv

import (
	"strings"

	"github.com/d-kuro/kirocc/internal/anthropic"
	"github.com/d-kuro/kirocc/internal/kiroproto"
)

// upstreamStopReasons maps the Kiro stop reasons that the response content does
// not already show. They mean the response is incomplete, so they outrank the
// tool calls it carries. Reasons not listed here (END_TURN, TOOL_USE, unknown
// values) leave the decision to the content.
var upstreamStopReasons = map[string]string{
	kiroproto.StopReasonMaxTokens:             anthropic.StopReasonMaxTokens,
	kiroproto.StopReasonContentFiltered:       anthropic.StopReasonRefusal,
	kiroproto.StopReasonContextWindowExceeded: anthropic.StopReasonContextWindowExceeded,
	kiroproto.StopReasonPauseTurn:             anthropic.StopReasonPauseTurn,
	// Anthropic has no equivalent; this is the reason clients compact on.
	kiroproto.StopReasonCompactionRequired: anthropic.StopReasonContextWindowExceeded,
}

// resolveStopReason returns the stop_reason and stop_sequence for the Anthropic
// response. An adapter-side stop wins: the client received nothing past it.
func (a *responseAccumulator) resolveStopReason() (stopReason string, stopSequence any) {
	if a.StopReason == anthropic.StopReasonStopSequence {
		return a.StopReason, a.StopSequence
	}
	if a.StopReason != "" {
		return a.StopReason, nil
	}
	if reason, ok := upstreamStopReasons[a.UpstreamStopReason]; ok {
		return reason, nil
	}
	if a.HasToolUse {
		return anthropic.StopReasonToolUse, nil
	}
	return anthropic.StopReasonEndTurn, nil
}

// StoppedEarly reports whether the response was cut off, refused or paused
// instead of ending its turn or waiting for a tool. Nothing may follow it in the
// same message.
func (a *responseAccumulator) StoppedEarly() bool {
	reason, _ := a.resolveStopReason()
	return reason != anthropic.StopReasonEndTurn && reason != anthropic.StopReasonToolUse
}

// stopDetails returns the stop_details of the Anthropic response: an object for
// a refusal, nil for every other stop reason. Category and explanation are both
// null when upstream names no policy area.
func (a *responseAccumulator) stopDetails(stopReason string) any {
	if stopReason != anthropic.StopReasonRefusal {
		return nil
	}
	details := map[string]any{"type": anthropic.StopReasonRefusal, "category": nil, "explanation": nil}
	if a.RefusalCategory != "" && a.RefusalCategory != kiroproto.RefusalCategoryUnknown {
		details["category"] = strings.ToLower(a.RefusalCategory)
		if a.RefusalExplanation != "" {
			details["explanation"] = a.RefusalExplanation
		}
	}
	return details
}
