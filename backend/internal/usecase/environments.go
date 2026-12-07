package usecase

import "strings"

// Teams spell the same environment differently: one repo's "prod" is
// another's "production". Rules and checks compare environments through
// CanonicalEnvironment so an admin's "production" rule covers a repo whose
// GitHub environment is "prod". Deployments keep the repo's own name; only
// matching uses the canonical one. Anything not listed matches only itself.
var environmentAliases = map[string]string{
	"production": "production", "prod": "production", "prd": "production", "live": "production",
	"staging": "staging", "stage": "staging", "stg": "staging",
	"development": "development", "dev": "development", "develop": "development",
}

// CanonicalEnvironment is the name environment is matched by: its family
// ("production", "staging", "development") or itself, lowercased.
func CanonicalEnvironment(environment string) string {
	e := strings.ToLower(strings.TrimSpace(environment))
	if c, ok := environmentAliases[e]; ok {
		return c
	}
	return e
}

// SameEnvironment reports whether a and b name the same environment.
func SameEnvironment(a, b string) bool { return CanonicalEnvironment(a) == CanonicalEnvironment(b) }
