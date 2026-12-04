// Package skill embeds the usage skill that the MCP server hands to clients.
package skill

import _ "embed"

//go:embed SKILL.md
var Text string
