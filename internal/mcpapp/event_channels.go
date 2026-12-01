package mcpapp

import (
	"agent-overflow/internal/eventchan"
	"agent-overflow/internal/mcpstatus"
)

const (
	OAuthCompletedChannel = eventchan.Typed[OAuthCompletedEvent](eventchan.MCPOAuthCompleted)
	StatusChannel         = eventchan.Typed[mcpstatus.ServerStatus](eventchan.MCPStatus)
)
