package linode

import (
	"testing"

	"github.com/linode/linodego/v3"
	"github.com/stretchr/testify/require"

	"go.woodpecker-ci.org/autoscaler/engine/types"
)

func TestCapabilities(t *testing.T) {
	p := &provider{instanceType: &linodego.LinodeType{ID: "g6-nanode-1"}}
	want := types.Capability{Platform: "linux/amd64", Backend: types.BackendDocker, InstanceType: "g6-nanode-1"}
	caps, err := p.Capabilities(t.Context())
	require.NoError(t, err)
	require.Equal(t, []types.Capability{want}, caps)

	p.region = &linodego.Region{ID: "us-east"}
	want.Location = "us-east"
	caps, err = p.Capabilities(t.Context())
	require.NoError(t, err)
	require.Equal(t, []types.Capability{want}, caps)
}
