package mcpauth

// Hooks for the external test package: the display rules of the consent page
// are checked on inputs no HTTP request can carry, such as a non-ASCII host.
var (
	DisplayClientName   = displayClientName
	RedirectDisplayHost = redirectDisplayHost
)
