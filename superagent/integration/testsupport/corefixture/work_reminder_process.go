package corefixture

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
)

func PostReply(ctx context.Context, p *Process, token string, reply ticketpkg.ReplyIssueRequest) error {
	req, err := NewMCPToolRequest(ctx, p.Endpoint, token, "reply_issue", reply)
	if err != nil {
		return err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("reply returned HTTP %d", res.StatusCode)
	}
	var response mcpTestResponse
	if err := json.NewDecoder(res.Body).Decode(&response); err != nil {
		return err
	}
	if response.Error != nil {
		return fmt.Errorf("reply failed: %s", response.Error.Message)
	}
	var result MCPTestToolResult
	if err := json.Unmarshal(response.Result, &result); err != nil {
		return err
	}
	if result.IsError {
		return fmt.Errorf("reply failed: %s", result.StructuredContent)
	}
	return nil
}
