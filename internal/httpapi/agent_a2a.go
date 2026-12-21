//go:build a2a

package httpapi

import (
	"context"
	"fmt"
	"strings"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	a2aagent "trpc.group/trpc-go/trpc-agent-go/agent/a2aagent"
)

func loadRemoteA2AAgents(_ context.Context, endpoints []string) ([]agent.Agent, error) {
	result := make([]agent.Agent, 0, len(endpoints))
	for _, endpoint := range endpoints {
		endpoint = strings.TrimSpace(endpoint)
		if endpoint == "" {
			continue
		}
		remote, err := a2aagent.New(
			a2aagent.WithAgentCardURL(endpoint),
			a2aagent.WithEnableStreaming(true),
			a2aagent.WithUserIDHeader("X-User-ID"),
		)
		if err != nil {
			return nil, fmt.Errorf("initialize A2A agent %q: %w", endpoint, err)
		}
		result = append(result, remote)
	}
	if len(result) == 0 {
		return nil, fmt.Errorf("JURIONA_AGENT_A2A_URLS must contain at least one URL for agentMode=a2a")
	}
	return result, nil
}
