// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package restroute

import (
	"context"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/openbkn-ai/bkn-foundry/comm-go/entitlement"
	"github.com/openbkn-ai/bkn-foundry/comm-go/entitlement/socket"
	"github.com/openbkn-ai/licverify"
)

// ReplyRewrite adds to the answer of a REST route the core serves. The core
// hands the hook the success body it is about to write (before it is encoded
// in the format the caller asked for, JSON or TOON) and writes whatever the
// hook returns. A hook that fails turns the answer into that error.
//
// It sits where the core's answer is complete and nothing has been written yet,
// so the enterprise result is what the format negotiation, the response size
// accounting and the lifecycle receipt all see. It never changes what the core
// computed, only what is appended to it, and with nothing registered the body
// is written as it always was.
type ReplyRewrite struct {
	Capability string
	MinEdition licverify.Edition

	// Method and Path identify the route, Path relative to the router group,
	// for example "/kn/get_kn_detail". The rewrite applies on every surface
	// that serves the route.
	Method string
	Path   string

	// Rewrite receives the request context, the parameters the route's handler
	// parsed from the request (SetReplyParams; nil when it set none) and the body.
	Rewrite func(ctx context.Context, params map[string]any, body any) (any, error)
}

const replyParamsKey = "restroute.reply_params"

// SetReplyParams records, for the route's reply rewrite, the request parameters
// the handler already parsed (the request body is consumed by then).
func SetReplyParams(c *gin.Context, params map[string]any) {
	if c != nil {
		c.Set(replyParamsKey, params)
	}
}

// Allowed reports whether the licence in force covers the rewrite.
func (r ReplyRewrite) Allowed() bool { return entitlement.AtLeast(r.MinEdition) }

var rewrites = socket.New[ReplyRewrite]("restroute reply rewrite")

// RegisterRewrite adds a reply rewrite. Assembly time only.
func RegisterRewrite(r ReplyRewrite) {
	if r.Method == "" || r.Path == "" || r.Rewrite == nil || r.Capability == "" {
		panic("restroute: RegisterRewrite with an incomplete ReplyRewrite (needs Method, Path, Capability, Rewrite)")
	}
	rewrites.Add(r.Method+" "+r.Path, r.Capability, r.MinEdition, r)
}

// RewriteReply applies the rewrite registered for the route c is serving, if the
// licence covers it. ok is false when there is none.
func RewriteReply(c *gin.Context, body any) (rewritten any, ok bool, err error) {
	if body == nil || c == nil || rewrites.Len() == 0 {
		return body, false, nil
	}
	full := c.FullPath()
	for _, r := range rewrites.All() {
		if r.Method != c.Request.Method || !strings.HasSuffix(full, r.Path) || !r.Allowed() {
			continue
		}
		params, _ := c.Get(replyParamsKey)
		typed, _ := params.(map[string]any)
		out, err := r.Rewrite(c.Request.Context(), typed, body)
		if err != nil {
			return nil, true, err
		}
		return out, true, nil
	}
	return body, false, nil
}

func resetRewrites() { rewrites.ResetForTest() }
