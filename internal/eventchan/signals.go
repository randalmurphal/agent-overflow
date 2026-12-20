package eventchan

// Payload-less channels whose wire data is JSON `{}` (EmptySignal).
const (
	AccessDevicesChangedSignal  = EmptySignal(AccessDevicesChanged)
	AgentComputersChangedSignal = EmptySignal(AgentComputersChanged)
	ComputerRoutesChangedSignal = EmptySignal(ComputerRoutesChanged)
	OwnDevicesChangedSignal     = EmptySignal(OwnDevicesChanged)
)

// Payload-less refetch/invalidation nudge channels whose wire data is JSON null (Signal).
const (
	KeybindingsUpdatedSignal         = Signal(KeybindingsUpdated)
	ProviderAccountListingSignal     = Signal(ProviderAccountListing)
	ProviderAccountsChangedSignal    = Signal(ProviderAccountsChanged)
	SoundChangedSignal               = Signal(SoundChanged)
	ThemeChangedSignal               = Signal(ThemeChanged)
	TrackerConnectionsUpdatedSignal  = Signal(TrackerConnectionsUpdated)
	TrackerSetupUpdatedSignal        = Signal(TrackerSetupUpdated)
	WorkflowWorktreeRetainedSignal   = Signal(WorkflowWorktreeRetained)
	WorkflowDefinitionsChangedSignal = Signal(WorkflowDefinitionsChanged)
	WorkingSpritesChangedSignal      = Signal(WorkingSpritesChanged)
)
