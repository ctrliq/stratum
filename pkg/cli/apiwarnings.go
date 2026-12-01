package cli

import (
	"context"
	"regexp"

	"k8s.io/client-go/rest"
)

// apiDeprecation matches the two forms of the apiserver's own deprecation
// warning: for an API ("v1 Endpoints is deprecated in v1.33+; use ...") and
// for a field ("metadata.annotations[...]: deprecated since v1.19, ..."). Both
// patterns are anchored, because other warnings quote names the user chose,
// and a container named "deprecated" must not hide a PodSecurity warning.
var apiDeprecation = regexp.MustCompile(`^\S+ \S+ is deprecated\b|^\S+: deprecated since v\d`)

// apiWarnings is the client-go warning handler every stratum command runs
// with. An apiserver deprecation warning names an API that stratum itself
// calls, which the admin running the command cannot act on, so it is dropped.
// Every other warning is logged the way client-go's default handler logs it.
type apiWarnings struct{}

func (apiWarnings) HandleWarningHeaderWithContext(ctx context.Context, code int, agent, message string) {
	if apiDeprecation.MatchString(message) {
		return
	}
	rest.WarningLogger{}.HandleWarningHeaderWithContext(ctx, code, agent, message)
}
