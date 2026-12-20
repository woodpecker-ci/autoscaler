package scaleway

import (
	"testing"

	"github.com/scaleway/scaleway-sdk-go/api/instance/v1"
	"github.com/scaleway/scaleway-sdk-go/scw"
	"github.com/stretchr/testify/require"

	"go.woodpecker-ci.org/autoscaler/engine/types"
)

func TestCapabilities(t *testing.T) {
	x86 := &instance.ServerType{Arch: instance.ArchX86_64}
	p := &provider{candidates: []deployCandidate{
		{rawType: "DEV1-S", zone: scw.ZoneFrPar1, serverType: x86},
		{rawType: "DEV1-M", zone: scw.ZoneFrPar1, serverType: x86},
		{rawType: "unknown", zone: scw.ZoneFrPar2, serverType: &instance.ServerType{}},
	}}

	caps, err := p.Capabilities(t.Context())
	require.NoError(t, err)
	require.Equal(t, []types.Capability{
		{Platform: "linux/amd64", Backend: types.BackendDocker, Location: "fr-par-1"},
	}, caps)
}
