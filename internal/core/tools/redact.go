package tools

import "regexp"

// Redaction — centrálny sanitiser tool outputov (requirement AK "secrets nikdy v
// output"). Aplikuje sa v dispatchi (loop.go runTool) PRED uložením evidence aj
// pred returnom modelu — model aj evidence store dostanú už očistený output.
//
// Scrubuje credential-shaped substrings:
//   - GitLab PAT: glpat-[A-Za-z0-9_-]{20,}  (≥20 chars body)
//   - OpenAI-style secret: sk-[A-Za-z0-9_-]{20,} (≥20 chars body)
//   - DSN password segment: ://user:pass@host → ://user:***@host
//   - password=param: password/pwd/passwd=<value> → ***
//   - Bearer hodnota: "Bearer <token>" → "Bearer ***"
//
// DSN hodnota sa NEscrubuje celá (len password časť) — host/path ostáva pre
// diagnostiku. Žiadna secret hodnota sa nikdy nedostane do outputu ani evidence.
var (
	reGitLabPAT = regexp.MustCompile(`glpat-[A-Za-z0-9_-]{20,}`)
	reSecretTok = regexp.MustCompile(`sk-[A-Za-z0-9_-]{20,}`)
	reDSNPass   = regexp.MustCompile(`(://[^:/@]+:)[^@]+(@)`)
	rePassParam = regexp.MustCompile(`(?i)(password|passwd|pwd)=+[^\s&]+`)
	reBearer    = regexp.MustCompile(`(?i)bearer\s+[A-Za-z0-9._\-]+`)
)

// RedactOutput — očisti credential-shaped substrings z tool outputu. Pure
// string→string (test-friendly, deterministická). Prázdny vstup → prázdny.
func RedactOutput(s string) string {
	if s == "" {
		return ""
	}
	s = reGitLabPAT.ReplaceAllString(s, "glpat-***REDACTED***")
	s = reSecretTok.ReplaceAllString(s, "sk-***REDACTED***")
	s = reDSNPass.ReplaceAllString(s, "${1}***REDACTED***${2}")
	s = rePassParam.ReplaceAllString(s, "${1}=***REDACTED***")
	s = reBearer.ReplaceAllString(s, "Bearer ***REDACTED***")
	return s
}

// Generated/modified by AI Hermes Agent v0.18.2, used model gti-litellm/glm-5.3
