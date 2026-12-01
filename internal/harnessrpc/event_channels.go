package harnessrpc

import (
	"agent-overflow/internal/eventchan"
	"agent-overflow/internal/harness"
	"agent-overflow/internal/harness/forgefake"
)

const (
	harnessForgeChannel   = eventchan.Typed[forgefake.Invocation](eventchan.HarnessForge)
	harnessMockChannel    = eventchan.Typed[harnessMockEvent](eventchan.HarnessMock)
	harnessPerfChannel    = eventchan.Typed[harnessPerfEvent](eventchan.HarnessPerf)
	harnessReplayChannel  = eventchan.Typed[harness.ReplayStatus](eventchan.HarnessReplay)
	harnessUIQueryChannel = eventchan.Typed[harnessUIQueryEvent](eventchan.HarnessUIQuery)
)
