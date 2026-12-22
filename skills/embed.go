// Package skills contains the versioned, offline Agent Skill.
package skills

import "embed"

//go:embed gssh/SKILL.md gssh/agents/openai.yaml
var Files embed.FS
