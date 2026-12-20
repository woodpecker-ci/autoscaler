package hetznercloud

import (
	"context"
	"fmt"

	"github.com/hetznercloud/hcloud-go/v2/hcloud"
	"github.com/rs/zerolog/log"
	"github.com/urfave/cli/v3"

	"go.woodpecker-ci.org/autoscaler/config"
	"go.woodpecker-ci.org/autoscaler/engine"
	"go.woodpecker-ci.org/autoscaler/engine/inits/cloudinit"
	"go.woodpecker-ci.org/autoscaler/engine/types"
	"go.woodpecker-ci.org/autoscaler/providers/hetznercloud/hcapi"
	"go.woodpecker-ci.org/autoscaler/utils"
	"go.woodpecker-ci.org/woodpecker/v3/woodpecker-go/woodpecker"
)

// blackhole metadata services so running steps can not extract agent token from user-data
// https://docs.hetzner.cloud/ (Server Metadata, http://169.254.169.254/hetzner/v1)
var blackholeMetadataAPI = []string{
	"ip -4 route add blackhole 169.254.169.254/32",
}

type provider struct {
	name             string
	deployCandidates []deployCandidate
	sshKeys          []string
	labels           map[string]string
	config           *config.Config
	networks         []string
	firewalls        []string
	enableIPv4       bool
	enableIPv6       bool
	client           hcapi.Client
}

func New(ctx context.Context, c *cli.Command, config *config.Config) (types.Provider, error) {
	p := &provider{
		name: "hetznercloud",

		sshKeys:    c.StringSlice("hetznercloud-ssh-keys"),
		firewalls:  c.StringSlice("hetznercloud-firewalls"),
		networks:   c.StringSlice("hetznercloud-networks"),
		enableIPv4: c.Bool("hetznercloud-public-ipv4-enable"),
		enableIPv6: c.Bool("hetznercloud-public-ipv6-enable"),
		config:     config,
	}

	p.client = hcapi.NewClient(hcloud.WithToken(c.String("hetznercloud-api-token")))

	if err := p.resolveServerConfigs(ctx, c.StringSlice("hetznercloud-server-type"), c.String("hetznercloud-image")); err != nil {
		return nil, err
	}

	defaultLabels := make(map[string]string, 0)
	defaultLabels[engine.LabelPool] = p.config.PoolID
	defaultLabels[engine.LabelImage] = p.deployCandidates[0].image.Name

	userLabels := c.StringSlice("hetznercloud-labels")
	if err := utils.CheckReservedTags(userLabels, engine.LabelPrefix, ErrIllegalLabelPrefix); err != nil {
		return nil, fmt.Errorf("%s: %w", p.name, err)
	}

	labels, err := utils.SliceToMap(userLabels, "=")
	if err != nil {
		return nil, fmt.Errorf("%s: %w", p.name, err)
	}

	p.labels = utils.MergeMaps(labels, defaultLabels)

	return p, nil
}

func (p *provider) DeployAgent(ctx context.Context, agent *woodpecker.Agent, capability types.Capability) error {
	if capability.Backend != types.BackendDocker {
		return fmt.Errorf("hetzner only support docker backend")
	}

	userData, err := cloudinit.RenderUserDataTemplate(p.config, agent, cloudinit.RenderOption{
		Capability: capability,
		PreExec:    blackholeMetadataAPI,
	})
	if err != nil {
		return fmt.Errorf("%s: cloudinit.RenderUserDataTemplate: %w", p.name, err)
	}

	sshKeys := make([]*hcloud.SSHKey, 0)
	for _, item := range p.sshKeys {
		key, _, err := p.client.SSHKey().GetByName(ctx, item)
		if err != nil {
			return fmt.Errorf("%s: SSHKey.GetByName: %w", p.name, err)
		}
		if key == nil {
			return fmt.Errorf("%s: %w: %s", p.name, ErrSSHKeyNotFound, item)
		}
		sshKeys = append(sshKeys, key)
	}

	networks := make([]*hcloud.Network, 0)
	for _, item := range p.networks {
		network, _, err := p.client.Network().GetByName(ctx, item)
		if err != nil {
			return fmt.Errorf("%s: Network.GetByName: %w", p.name, err)
		}
		if network == nil {
			return fmt.Errorf("%s: %w: %s", p.name, ErrNetworkNotFound, item)
		}
		networks = append(networks, network)
	}

	firewalls := make([]*hcloud.ServerCreateFirewall, 0)
	for _, item := range p.firewalls {
		fw, _, err := p.client.Firewall().GetByName(ctx, item)
		if err != nil {
			return fmt.Errorf("%s: Firewall.GetByName: %w", p.name, err)
		}
		if fw == nil {
			return fmt.Errorf("%s: %w: %s", p.name, ErrFirewallNotFound, item)
		}
		firewalls = append(firewalls, &hcloud.ServerCreateFirewall{Firewall: hcloud.Firewall{ID: fw.ID}})
	}

	serverCreateOpts := hcloud.ServerCreateOpts{
		Name:      agent.Name,
		UserData:  userData,
		SSHKeys:   sshKeys,
		Networks:  networks,
		Firewalls: firewalls,
		Labels:    p.labels,
		PublicNet: &hcloud.ServerCreatePublicNet{
			EnableIPv4: p.enableIPv4,
			EnableIPv6: p.enableIPv6,
		},
	}

	// First pass: resolve all configured entries and filter to those that
	// match the requested capability and whose location actually supports
	// the server type. We need this list up front so that we can correctly
	// distinguish "no last entry to error on" from "last viable entry
	// failed".
	candidates := make([]deployCandidate, 0, len(p.deployCandidates))
	for _, c := range p.deployCandidates {
		// Filter by requested capability (arch). cap is always one of the
		// platforms we returned from Capabilities, so a mismatch here just
		// means this entry is for a different arch in the fallback chain.
		platform := "linux/" + hcloudArchToGoArch(c.serverType.Architecture)
		if platform == capability.Platform {
			candidates = append(candidates, c)
		}
	}

	if len(candidates) == 0 {
		return fmt.Errorf("%s: %w: %s", p.name, ErrNoMatchingServerType, capability.Platform)
	}

	for i, c := range candidates {
		serverCreateOpts.Location = c.location
		serverCreateOpts.ServerType = c.serverType
		serverCreateOpts.Image = c.image

		var locationName string
		if c.location != nil {
			locationName = c.location.Name
		}
		log.Info().Msgf("create agent: location = %s type = %s", locationName, c.serverType.Name)

		_, _, err = p.client.Server().Create(ctx, serverCreateOpts)
		if err == nil {
			return nil
		}

		// Continue to next fallback entry only if the resource is unavailable.
		if !hcloud.IsError(err, hcloud.ErrorCodeResourceUnavailable) {
			return fmt.Errorf("%s: Server.Create: %w", p.name, err)
		}

		// Only log and continue if there are more candidates left.
		if i < len(candidates)-1 {
			log.Warn().Msgf(
				"create agent failed: location = %s type = %s: %s",
				locationName, c.serverType.Name, err,
			)
			continue
		}

		// Last candidate failed.
		return fmt.Errorf("%s: Server.Create: %w", p.name, err)
	}

	return nil
}

func (p *provider) RemoveAgent(ctx context.Context, agent *woodpecker.Agent) error {
	server, err := p.getAgent(ctx, agent)
	if err != nil {
		return fmt.Errorf("%s: getAgent %w", p.name, err)
	}

	if server == nil {
		return nil
	}

	_, _, err = p.client.Server().DeleteWithResult(ctx, server)
	if err != nil {
		return fmt.Errorf("%s: Server.DeleteWithResults %w", p.name, err)
	}

	return nil
}

func (p *provider) ListDeployedAgentNames(ctx context.Context) ([]string, error) {
	var names []string

	servers, err := p.client.Server().AllWithOpts(ctx,
		hcloud.ServerListOpts{
			LabelSelector: fmt.Sprintf("%s==%s", engine.LabelPool, p.config.PoolID),
		})
	if err != nil {
		return nil, fmt.Errorf("%s: Server.AllWithOpts %w", p.name, err)
	}

	for _, server := range servers {
		names = append(names, server.Name)
	}

	return names, nil
}

func (p *provider) BillingModel() types.BillingModel {
	return types.BillingHourlyRoundUp
}

func (p *provider) Capabilities(_ context.Context) ([]types.Capability, error) {
	var caps []types.Capability

	for _, c := range p.deployCandidates {
		capability := types.Capability{
			Platform:     "linux/" + hcloudArchToGoArch(c.serverType.Architecture),
			Backend:      types.BackendDocker,
			InstanceType: c.serverType.Name,
		}
		if c.location != nil {
			capability.Location = c.location.Name
		}
		caps = types.AppendCapability(caps, capability)
	}
	return caps, nil
}
