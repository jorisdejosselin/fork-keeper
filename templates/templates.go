// Package templates embeds the workflow file every managed fork gets.
package templates

import _ "embed"

//go:embed fork-keeper.yml
var Workflow string
