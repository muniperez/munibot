package claude

import (
	"strings"

	"github.com/muniperez/munibot/internal/workers"
	"github.com/muniperez/munibot/internal/workers/headless"
)

// commandBuilder returns the `claude -p` invocation. The prompt is sent on
// stdin (Claude Code reads it when no prompt argument is given), so task text
// never appears in process arguments. Prompts are denied rather than answered:
// --permission-prompts none (v2.1.259+) makes unresolved requests fail closed.
func commandBuilder(allowedTools []string) func(headless.CommandRequest) (headless.Command, error) {
	return func(req headless.CommandRequest) (headless.Command, error) {
		prompt := strings.TrimSpace(req.Prompt)
		if len(req.AcceptanceCriteria) > 0 {
			prompt += "\n\nAcceptance criteria:\n"
			for _, c := range req.AcceptanceCriteria {
				prompt += "- " + strings.TrimSpace(c) + "\n"
			}
		}
		if strings.TrimSpace(prompt) == "" {
			return headless.Command{}, invalid("Claude Code task prompt is empty")
		}
		args := []string{
			"-p", "--output-format", "stream-json", "--verbose",
			"--permission-mode", "acceptEdits", "--permission-prompts", "none",
			// Repository hooks, env, helpers and .mcp.json would run
			// under -p without a trust prompt; load user settings only.
			"--setting-sources", "user",
			"--strict-mcp-config", "--mcp-config", `{"mcpServers":{}}`,
		}
		if len(allowedTools) > 0 {
			args = append(args, "--allowedTools", strings.Join(allowedTools, ","))
		}
		if req.Model != "" {
			if strings.HasPrefix(req.Model, "-") {
				return headless.Command{}, invalid("Claude Code model name is invalid")
			}
			args = append(args, "--model", req.Model)
		}
		if req.Resume != nil {
			if req.Resume.ID == "" || strings.HasPrefix(string(req.Resume.ID), "-") {
				return headless.Command{}, &workers.Error{
					Kind: workers.ErrResumeExpired, Provider: workers.ProviderClaudeCode,
					Transport: Transport, Diagnostic: "session reference has no usable Claude Code session ID",
				}
			}
			args = append(args, "--resume", string(req.Resume.ID))
		}
		return headless.Command{Args: args, Stdin: []byte(prompt + "\n")}, nil
	}
}
