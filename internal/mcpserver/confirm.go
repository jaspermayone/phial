package mcpserver

import (
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jaspermayone/phial/internal/render"
	"github.com/jaspermayone/phial/internal/store"
)

// This file holds the confirmation gate. Some tool calls change memory
// that the user must agree to first: applying or rejecting a proposal from
// extraction, and retracting a phial in a shared pool. For these calls,
// phial asks the user directly with a form elicitation, and it does what the
// user chose, not what the agent asked for.
//
// The handlers use the multi round-trip pattern (SEP-2322). The first call
// returns an input-required result with the form and a request state. The
// client shows the form and calls the tool again with the user's answer. On
// protocol 2026-07-28 the client does the retry. On older protocols the SDK's
// server middleware sends elicitation/create itself and calls the handler
// again, so one handler serves both.
//
// The gate is a stronger check than instructions, but it is not perfect. A
// client can answer a form without a person, for example with a Claude Code
// Elicitation hook. phial cannot see that.

// confirmKey is the input request ID of the confirmation form.
const confirmKey = "confirm"

// canElicitForm reports whether the client that sent req can show a form
// elicitation. It is the one place that decides between the gate and the
// old behaviour: when it is false, the handlers do what the agent asked,
// with no form, as they did before the gate.
//
// The capabilities come from the request _meta on 2026-07-28 and from
// initialize on older protocols. An elicitation capability with neither
// "form" nor "url" means form mode, for backward compatibility. This is
// the same rule that ServerSession.Elicit uses.
func canElicitForm(req *mcp.CallToolRequest) bool {
	if req == nil {
		return false
	}
	caps := req.ClientCapabilities()
	if caps == nil || caps.Elicitation == nil {
		return false
	}
	return caps.Elicitation.Form != nil || caps.Elicitation.URL == nil
}

// confirmSchema is a flat form: one required choice and an optional note.
// It has no default, so the user must pick a choice.
func confirmSchema(choices []string, help string) map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"decision": map[string]any{
				"type":        "string",
				"title":       "Decision",
				"description": help,
				"enum":        choices,
			},
			"note": map[string]any{
				"type":        "string",
				"title":       "Note",
				"description": "Optional. phial gives it to the agent in the tool result.",
			},
		},
		"required": []string{"decision"},
	}
}

// askConfirm returns the input-required result that shows the form. state
// binds the answer to this call.
func askConfirm(message, state string, choices []string, help string) *mcp.CallToolResult {
	return &mcp.CallToolResult{
		InputRequests: mcp.InputRequestMap{
			confirmKey: &mcp.ElicitParams{
				Mode:            "form",
				Message:         message,
				RequestedSchema: confirmSchema(choices, help),
			},
		},
		RequestState: state,
	}
}

// answer is what the user did with the form.
type answer struct {
	action   string // accept, decline or cancel
	decision string // one of the choices, only when action is accept
	note     string
}

// readAnswer reads the user's answer from a retry. ok is false when the call
// carries no answer, so the handler must ask. An error means the answer is
// there but does not belong to this call or is not valid; the handler then
// changes nothing.
func readAnswer(req *mcp.CallToolRequest, state string, choices []string) (answer, bool, error) {
	if req == nil || req.Params == nil || req.Params.InputResponses == nil {
		return answer{}, false, nil
	}
	resp, found := req.Params.InputResponses[confirmKey]
	if !found {
		return answer{}, false, nil
	}
	if req.Params.RequestState != state {
		return answer{}, true, fmt.Errorf("the form answer does not belong to this call")
	}
	res, isElicit := resp.(*mcp.ElicitResult)
	if !isElicit || res == nil {
		return answer{}, true, fmt.Errorf("the form answer is not an elicitation result")
	}
	a := answer{action: res.Action}
	switch res.Action {
	case "decline", "cancel":
		return a, true, nil
	case "accept":
	default:
		return answer{}, true, fmt.Errorf("unknown form action %q", res.Action)
	}
	// On 2026-07-28 the SDK does not check the content against the schema,
	// so check it here.
	d, _ := res.Content["decision"].(string)
	valid := false
	for _, c := range choices {
		if d == c {
			valid = true
		}
	}
	if !valid {
		return answer{}, true, fmt.Errorf("the form answer has no valid decision (got %q)", d)
	}
	a.decision = d
	a.note, _ = res.Content["note"].(string)
	a.note = strings.TrimSpace(a.note)
	return a, true, nil
}

// noChange is the tool result when the user did not agree to a change.
func noChange(a answer, what string) *mcp.CallToolResult {
	var who string
	switch a.action {
	case "decline":
		who = "The user declined the confirmation form."
	case "cancel":
		who = "The user cancelled the confirmation form."
	default:
		who = fmt.Sprintf("The user chose %s.", a.decision)
	}
	return text(withNote(who+" Nothing changed: "+what+".", a.note))
}

func withNote(s, note string) string {
	if note == "" {
		return s
	}
	return s + "\nNote from the user: " + note
}

// ---- review ----

var reviewChoices = []string{"apply", "reject", "skip"}

func reviewState(id string) string { return "review " + id }

// proposalLines writes one proposal as the review list shows it.
func proposalLines(b *strings.Builder, p store.Proposal) {
	fmt.Fprintf(b, "- [%s] %s in %s", p.ID, p.Action, p.Subject)
	if p.Pool != "" {
		fmt.Fprintf(b, " (shared: %s)", p.Pool)
	}
	fmt.Fprintf(b, " · by %s · %s\n", p.ProposedBy, p.Reason)
	if p.Action == "retract" && p.Target != nil {
		fmt.Fprintf(b, "    retract [%s]: %s\n    because: %s\n", p.Target.ID, p.Target.Text, p.Text)
	} else if p.Target != nil {
		fmt.Fprintf(b, "    target [%s]: %s\n", p.Target.ID, render.Diff(p.Target.Text, p.Text))
	} else {
		fmt.Fprintf(b, "    + %s\n", p.Text)
	}
}

func reviewMessage(p *store.Proposal, asked string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "The agent asks to %s this proposed change to your memory.\n\n", strings.ToUpper(asked))
	proposalLines(&b, *p)
	b.WriteString("\napply: make the change. reject: drop it. skip: keep it pending and change nothing.")
	return b.String()
}

// ---- retract ----

var retractChoices = []string{"retract", "keep"}

func retractState(id string) string { return "retract " + id }

func retractMessage(p *store.Phial, reason string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "The agent asks to RETRACT a phial in the shared pool %q. Other people read this pool, and phial has no undo for a retract.\n\n", p.Pool)
	fmt.Fprintf(&b, "- [%s] %s in %s", p.ID, p.Kind, p.Subject)
	if p.CreatedBy != "" {
		fmt.Fprintf(&b, " · by %s", p.CreatedBy)
	}
	fmt.Fprintf(&b, "\n    %s\n    because: %s\n", p.Text, reason)
	b.WriteString("\nretract: mark it as no longer true. keep: change nothing.")
	return b.String()
}
