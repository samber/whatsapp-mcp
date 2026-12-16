package tools

import (
	"encoding/base64"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	// iconMIMEType is the media type of the embedded icon.
	iconMIMEType = "image/svg+xml"
	// iconSizeAny is the MCP size hint for scalable formats such as SVG.
	iconSizeAny = "any"
	// iconSVG is the same mark as site/public/favicon.svg: a white chat bubble
	// holding two linked rings, on a green rounded square. Keep both in sync.
	// It is inlined as a data URI so clients show it without fetching a URL,
	// which works for self-hosted instances too.
	iconSVG = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 32 32"><rect width="32" height="32" rx="7" fill="#25d366"/><g fill="#ffffff" stroke="#ffffff" stroke-width="1.5" stroke-linejoin="round"><rect x="5.75" y="6.75" width="20.5" height="15.5" rx="3.5"/><path d="M8.5 20.5V26.5L14.5 21.5z"/></g><g fill="none" stroke="#075e54" stroke-width="1.9" stroke-linejoin="round"><rect x="9" y="11" width="9.5" height="6" rx="3"/><rect x="13.5" y="11" width="9.5" height="6" rx="3"/></g></svg>`
)

// serverIcons returns the icons advertised in the server's implementation info.
func serverIcons() []mcp.Icon {
	return []mcp.Icon{{
		Source:   "data:" + iconMIMEType + ";base64," + base64.StdEncoding.EncodeToString([]byte(iconSVG)),
		MIMEType: iconMIMEType,
		Sizes:    []string{iconSizeAny},
	}}
}
