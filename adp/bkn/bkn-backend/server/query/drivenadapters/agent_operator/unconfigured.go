// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
package agent_operator

import (
	"context"
	"errors"
	"net/url"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/common"
	"github.com/openbkn-ai/bkn-foundry/comm-go/rest"
)

// errNotConfigured is what every call answers when the Execution Factory entry is absent from
// depServices, as in the Community edition. Callers see it as an unavailable dependency.
var errNotConfigured = errors.New("execution factory is not configured")

// unconfiguredClient stands in for the HTTP client when there is no Execution Factory to call.
// Only the two methods this package uses are implemented.
type unconfiguredClient struct{ rest.HTTPClient }

func (unconfiguredClient) GetNoUnmarshal(context.Context, string, url.Values, map[string]string) (int, []byte, error) {
	return 0, nil, errNotConfigured
}

func (unconfiguredClient) PostNoUnmarshal(context.Context, string, map[string]string, interface{}) (int, []byte, error) {
	return 0, nil, errNotConfigured
}

// newHTTPClient returns the shared client, or the unconfigured stand-in when neither URL is set.
func newHTTPClient(appSetting *common.AppSetting) rest.HTTPClient {
	if appSetting.ToolBoxUrl == "" && appSetting.MCPUrl == "" {
		return unconfiguredClient{}
	}
	return common.NewHTTPClient()
}
