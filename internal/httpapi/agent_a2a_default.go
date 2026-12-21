//go:build !a2a

package httpapi

import (
	"context"
	"fmt"

	"trpc.group/trpc-go/trpc-agent-go/agent"
)

func loadRemoteA2AAgents(context.Context, []string) ([]agent.Agent, error) {
	return nil, fmt.Errorf("A2A support is optional; build Juriona with -tags a2a and fetch trpc-a2a-go dependencies")
}
