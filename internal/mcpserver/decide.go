package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jaspermayone/phial/internal/render"
	"github.com/jaspermayone/phial/internal/store"
	"github.com/jaspermayone/phial/internal/tenant"
)

// This file holds the decision gate. Some changes need a person: applying
// or rejecting a proposal, and retracting or superseding a phial in a
// shared pool. MCP never makes these changes. It files a proposal when
// there is none, and it gives the user a link to the proposal's page in
// phial's web UI. Only a browser session with a CSRF token can apply or
// reject there, so a client that holds the MCP token cannot decide.
//
// When the client supports URL-mode elicitation, the link goes out as a
// multi round-trip input request (SEP-2322), and the client shows it to the
// user. Otherwise the link is in the tool result as text. Nothing here
// needs a stateful session: on a stateless HTTP handler, a 2025-11-25
// client has no capabilities that phial can see, so it gets the text.

// decideKey is the input request ID of the URL elicitation.
const decideKey = "decide"

// maxMessageText is the longest piece of stored text that goes into a
// tool result or an elicitation message. Proposal text comes from
// extraction or from an agent, so it is clipped.
const maxMessageText = 300

// Options configure the MCP server.
type Options struct {
	// PublicURL is phial's external URL (config public_url). Decision links
	// start with it. When it is empty, a link is a path only, and phial
	// sends no URL elicitation.
	PublicURL string
}

// decideURL is the web UI page for one proposal. It comes from the
// configured public URL, never from the request's Host header.
func (h *handlers) decideURL(id string) string {
	return strings.TrimRight(h.o.PublicURL, "/") + "/proposals/" + url.PathEscape(id)
}

// canElicitURL reports whether phial sends the decision link as a URL
// elicitation. It is the one place that decides between the elicitation
// and the text link. Both paths change nothing: the user decides in the
// web UI.
func (h *handlers) canElicitURL(req *mcp.CallToolRequest) bool {
	if req == nil || !strings.HasPrefix(h.o.PublicURL, "https://") && !strings.HasPrefix(h.o.PublicURL, "http://") {
		return false
	}
	caps := req.ClientCapabilities()
	return caps != nil && caps.Elicitation != nil && caps.Elicitation.URL != nil
}

// retried returns the client's answer to the URL elicitation, or nil on a
// first call. The answer only says whether the user opened the link. It is
// never consent to a change.
func retried(req *mcp.CallToolRequest) *mcp.ElicitResult {
	if req == nil || req.Params == nil {
		return nil
	}
	resp, ok := req.Params.InputResponses[decideKey]
	if !ok {
		return nil
	}
	if res, ok := resp.(*mcp.ElicitResult); ok && res != nil {
		return res
	}
	return &mcp.ElicitResult{}
}

// clip shortens s to n runes for a message.
func clip(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + fmt.Sprintf("... (%d more characters)", len(r)-n)
}

// sendToDecide returns the result that sends the user to decide on p.
// intro says what this call did. On a retry it reports the proposal's
// state as it is now.
func (h *handlers) sendToDecide(ctx context.Context, req *mcp.CallToolRequest, p *store.Proposal, intro string) *mcp.CallToolResult {
	link := h.decideURL(p.ID)
	if ans := retried(req); ans != nil {
		return h.decisionStatus(ctx, p.ID, ans)
	}
	if h.canElicitURL(req) {
		return &mcp.CallToolResult{
			InputRequests: mcp.InputRequestMap{
				decideKey: &mcp.ElicitParams{
					Mode:          "url",
					Message:       fmt.Sprintf("Decide on a proposed change to your memory in phial: %s in %s%s, proposed by %s.", p.Action, p.Subject, poolLabel(p.Pool), p.ProposedBy),
					URL:           link,
					ElicitationID: p.ID,
				},
			},
			RequestState: p.ID,
		}
	}
	var b strings.Builder
	b.WriteString(intro)
	b.WriteString("\n\n")
	proposalLines(&b, *p)
	fmt.Fprintf(&b, "\nThe user must apply or reject it in phial's web UI: %s\n", link)
	fmt.Fprintf(&b, "Give the user this link. You cannot apply or reject it. Call review with id %s later to see the result.", p.ID)
	return text(b.String())
}

// decisionStatus is the result of a retry: the state of the proposal now.
func (h *handlers) decisionStatus(ctx context.Context, id string, ans *mcp.ElicitResult) *mcp.CallToolResult {
	var b strings.Builder
	switch ans.Action {
	case "accept":
		b.WriteString("The user opened the decision page. ")
	case "decline":
		b.WriteString("The user declined to open the decision page. ")
	case "cancel":
		b.WriteString("The user dismissed the decision link. ")
	}
	b.WriteString("This call changed nothing. ")
	_, p, err := h.v.Proposal(ctx, id)
	if err != nil {
		b.WriteString(err.Error())
		return text(b.String())
	}
	if p.State == "pending" {
		fmt.Fprintf(&b, "Proposal %s is still pending. The user decides at %s. Call review with id %s later to see the result.", id, h.decideURL(id), id)
	} else {
		fmt.Fprintf(&b, "Proposal %s is %s by %s.", id, p.State, p.ResolvedBy)
	}
	return text(b.String())
}

func poolLabel(pool string) string {
	if pool == "" {
		return ""
	}
	return " (shared: " + pool + ")"
}

// proposalLines writes one proposal as the review list shows it. Stored
// text is clipped.
func proposalLines(b *strings.Builder, p store.Proposal) {
	fmt.Fprintf(b, "- [%s] %s in %s%s · by %s · %s\n", p.ID, p.Action, p.Subject, poolLabel(p.Pool), p.ProposedBy, clip(p.Reason, maxMessageText))
	switch {
	case p.Action == "retract" && p.Target != nil:
		fmt.Fprintf(b, "    retract [%s]: %s\n    because: %s\n", p.Target.ID, clip(p.Target.Text, maxMessageText), clip(p.Text, maxMessageText))
	case p.Target != nil && len(p.Target.Text)+len(p.Text) <= 2*maxMessageText:
		fmt.Fprintf(b, "    target [%s]: %s\n", p.Target.ID, render.Diff(p.Target.Text, p.Text))
	case p.Target != nil:
		fmt.Fprintf(b, "    target [%s]: %s\n    new text: %s\n", p.Target.ID, clip(p.Target.Text, maxMessageText), clip(p.Text, maxMessageText))
	default:
		fmt.Fprintf(b, "    + %s\n", clip(p.Text, maxMessageText))
	}
	if p.Action == "supersede" && p.Target != nil {
		if p.Kind != p.Target.Kind {
			fmt.Fprintf(b, "    kind: %s -> %s\n", p.Target.Kind, p.Kind)
		}
		if !slices.Equal(p.Paths, p.Target.Paths) {
			fmt.Fprintf(b, "    paths: %s -> %s\n", pathList(p.Target.Paths), pathList(p.Paths))
		}
	}
}

func pathList(ps []string) string {
	if len(ps) == 0 {
		return "(none)"
	}
	return strings.Join(ps, ", ")
}

// poolChange files a proposal for a retract or a supersede of a phial in a
// shared pool, and sends the user to decide. ok is false when the phial is
// in the caller's own store: the caller then makes the change directly.
//
// A retract or supersede in a pool removes the phial from every member's
// recall, and phial has no undo for it. So a person decides, not the
// agent.
func (h *handlers) poolChange(ctx context.Context, req *mcp.CallToolRequest, id string, prop store.Proposal) (*mcp.CallToolResult, bool) {
	src, _, err := h.v.Where(ctx, id)
	if err != nil {
		return failResult(err), true
	}
	if src.Pool == "" {
		return nil, false
	}
	if !src.Write {
		return failResult(tenant.ErrReadOnly), true
	}
	if ans := retried(req); ans != nil {
		// The request state names the proposal that the first call filed.
		// Only report it when it is a proposal for this phial.
		state := req.Params.RequestState
		if _, p, err := h.v.Proposal(ctx, state); err == nil && p.TargetID == id {
			return h.decisionStatus(ctx, state, ans), true
		}
		return failResult(errors.New("the input response does not belong to a proposal for " + id + "; nothing changed")), true
	}
	prop.TargetID = id
	prop.ProposedBy = h.v.Identity
	prop.Source = store.SourceMCP
	p, err := h.v.Propose(ctx, prop)
	if err != nil {
		return failResult(err), true
	}
	_, p, err = h.v.Proposal(ctx, p.ID)
	if err != nil {
		return failResult(err), true
	}
	intro := fmt.Sprintf("%s is in the shared pool %q, so a person must decide. phial filed proposal %s and did not change the phial.", id, src.Pool, p.ID)
	return h.sendToDecide(ctx, req, p, intro), true
}

func failResult(err error) *mcp.CallToolResult {
	r, _, _ := fail(err)
	return r
}
