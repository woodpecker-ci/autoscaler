package engine

import (
	"errors"
	"fmt"
	"maps"

	"go.woodpecker-ci.org/autoscaler/engine/types"
	"go.woodpecker-ci.org/woodpecker/v3/woodpecker-go/woodpecker"
)

// agentBucket is one (capability, label-set) slot the autoscaler can deploy
// into. Each bucket is rendered from one provider capability merged with
// the configured agent labels — agents we deploy for a bucket all advertise
// the same labels, so they pick up the same set of pending tasks.
type agentBucket struct {
	Capability types.Capability
	Labels     agentLabelSet
	// ConfiguredLabels is the exact custom-label generation deployed for this
	// bucket. Connected agents from an older config must be replaced.
	ConfiguredLabels map[string]string
}

// bucketState holds the per-bucket numbers the planner needs: how much
// work is queued for it and how many agents it currently has.
type bucketState struct {
	Bucket         agentBucket
	Pending        int
	Running        int
	PoolAgents     int // online (NoSchedule=false) pool agents matching this bucket
	ReusableAgents int // matching NoSchedule agents that can be reactivated
}

// bucketDecision is the per-bucket scaling decision Reconcile acts on.
type bucketDecision struct {
	Bucket agentBucket
	Delta  int // positive = scale up, negative = drain
}

// agentBuckets renders the buckets the autoscaler can deploy into, in
// stable order: capabilities first as advertised by the provider, each
// merged with the custom labels an agent will report after boot.
func (a *Autoscaler) agentBuckets() []agentBucket {
	if len(a.providerCapabilities) == 0 {
		return nil
	}
	out := make([]agentBucket, 0, len(a.providerCapabilities))
	for _, c := range a.providerCapabilities {
		labels := a.config.AgentLabelsFor(c)
		out = append(out, agentBucket{
			Capability:       c,
			Labels:           a.scope.agentLabelsFor(c, labels),
			ConfiguredLabels: labels,
		})
	}
	return out
}

// routeTaskToBucket returns the index of the first bucket that could pick
// the task up, or -1 if no configured bucket can run it. Tasks routed to
// -1 are unschedulable on this autoscaler — there is no point spinning up
// agents for them.
func routeTaskToBucket(task woodpecker.Task, buckets []agentBucket) int {
	for i, b := range buckets {
		if taskMatchesAgent(task.Labels, b.Labels) {
			return i
		}
	}
	return -1
}

// agentMatchesCapability reports whether an agent's reported (platform,
// backend) pair matches the given capability. We match on the
// woodpecker-reported pair rather than custom labels because that pair
// is a property of the machine and stable across config changes;
// CustomLabels can drift if the operator edits ExtraAgentLabels between
// reconciles.
func agentMatchesCapability(agent *woodpecker.Agent, capability types.Capability) bool {
	// an empty capability platform or backend is unknown and accepts any agent value
	return (capability.Platform == "" || agent.Platform == capability.Platform) &&
		(capability.Backend == "" || agent.Backend == string(capability.Backend))
}

var ErrOverlappingCapabilities = errors.New("provider capabilities overlap")

// checkCapabilitiesDisjoint rejects capabilities that one agent could match
// both of, as the agent would then be counted for the wrong one.
func checkCapabilitiesDisjoint(capabilities []types.Capability) error {
	overlap := func(a, b string) bool { return a == "" || b == "" || a == b }
	for i, a := range capabilities {
		for _, b := range capabilities[i+1:] {
			if overlap(a.Platform, b.Platform) && overlap(string(a.Backend), string(b.Backend)) {
				return fmt.Errorf("%w: %+v and %+v", ErrOverlappingCapabilities, a, b)
			}
		}
	}
	return nil
}

// agentMatchesBucket reports whether an agent belongs to the current
// generation of a bucket. Platform/backend identify the machine capability;
// connected agents must also advertise the labels from the current config.
// Never-connected agents have not reported CustomLabels yet, so their recorded
// deploy capability is enough while they boot.
func agentMatchesBucket(agent *woodpecker.Agent, bucket agentBucket) bool {
	if !agentMatchesCapability(agent, bucket.Capability) {
		return false
	}
	return agent.LastContact == 0 || maps.Equal(agent.CustomLabels, bucket.ConfiguredLabels)
}

// matchAgentToBucket returns the index of the current bucket generation the
// given agent belongs to, or -1 if none.
func matchAgentToBucket(agent *woodpecker.Agent, buckets []agentBucket) int {
	for i, b := range buckets {
		if agentMatchesBucket(agent, b) {
			return i
		}
	}
	return -1
}

// computeBucketStates routes pending tasks and pool agents to their buckets,
// and attributes running work to the pool agent executing it (via AgentID).
// Pending tasks matching no bucket are counted in unmatchedPending. Running
// work on a pool agent whose capability no longer maps to a bucket is counted
// in unmatchedRunning; running work on agents outside this pool (static
// agents, or not yet assigned) is ignored because it is not this pool's demand.
func computeBucketStates(
	buckets []agentBucket,
	pending, running []woodpecker.Task,
	poolAgents map[string]*woodpecker.Agent,
) (states []bucketState, unmatchedPending, unmatchedRunning int) {
	states = make([]bucketState, len(buckets))
	for i, b := range buckets {
		states[i].Bucket = b
	}

	// Index schedulable pool agents by their woodpecker ID and count them
	// against their bucket in one pass, so running work can be attributed to
	// the agent (and thus bucket) actually executing it.
	poolAgentsByID := make(map[int64]*woodpecker.Agent, len(poolAgents))
	for _, agent := range poolAgents {
		if agent.NoSchedule {
			if i := matchAgentToBucket(agent, buckets); i >= 0 {
				states[i].ReusableAgents++
			}
			continue
		}
		if agent.ID != 0 {
			poolAgentsByID[agent.ID] = agent
		}
		i := matchAgentToBucket(agent, buckets)
		if i < 0 {
			// Agent matches no current bucket (e.g. config change). Leave it
			// alone; the regular idle/stale paths will drain it.
			continue
		}
		states[i].PoolAgents++
	}

	for _, t := range pending {
		i := routeTaskToBucket(t, buckets)
		if i < 0 {
			unmatchedPending++
			continue
		}
		states[i].Pending++
	}
	for _, t := range running {
		agent, ok := poolAgentsByID[t.AgentID]
		if !ok {
			// Not running on a schedulable agent of this pool.
			continue
		}
		i := matchAgentToBucket(agent, buckets)
		if i < 0 {
			unmatchedRunning++
			continue
		}
		states[i].Running++
	}
	return states, unmatchedPending, unmatchedRunning
}
