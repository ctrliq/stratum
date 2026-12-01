package cli

import (
	"context"
	"strings"

	"k8s.io/client-go/rest"
)

// apiWarnings is the client-go warning handler every stratum command runs
// with. An apiserver deprecation warning names an API that stratum itself
// calls, which the admin running the command cannot act on, so it is dropped.
// Every other warning is logged the way client-go's default handler logs it.
type apiWarnings struct{}

func (apiWarnings) HandleWarningHeaderWithContext(ctx context.Context, code int, agent, message string) {
	if strings.Contains(strings.ToLower(message), "deprecated") {
		return
	}
	rest.WarningLogger{}.HandleWarningHeaderWithContext(ctx, code, agent, message)
}
