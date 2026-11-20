//go:build linux

// Copyright 2026 The Agent Substrate Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package actornet

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strconv"
	"sync"

	"go.ate.dev/substrate/internal/netns"
	"go.ate.dev/substrate/internal/nodepath"

	"github.com/vishvananda/netlink"
)

// Creating and deleting network namespaces is serialized node-wide in the
// kernel (RTNL and, on deletion, RCU grace periods in cleanup_net). Every veth
// sandbox network is identical but for its namespaces' names, so the worker
// keeps built namespace pairs and only renames them per actor.
const (
	// netnsPoolMaxEnv caps the spare pairs a worker keeps. 0 disables the pool:
	// every activation creates its namespaces and every teardown deletes them.
	netnsPoolMaxEnv     = "ATE_NETNS_POOL_MAX"
	defaultNetNSPoolMax = 32
	// netnsPoolMinEnv is how many spare pairs the worker builds ahead of
	// demand, in the background, so a first activation finds one too.
	netnsPoolMinEnv     = "ATE_NETNS_POOL_MIN"
	defaultNetNSPoolMin = 4
)

// defaultNetNSPool is the worker's pool, or nil when it is disabled.
var defaultNetNSPool = sync.OnceValue(func() *netnsPool {
	maxSpares := envInt(netnsPoolMaxEnv, defaultNetNSPoolMax)
	if maxSpares <= 0 {
		return nil
	}
	return newNetNSPool(envInt(netnsPoolMinEnv, defaultNetNSPoolMin), maxSpares)
})

func envInt(key string, def int) int {
	v, ok := os.LookupEnv(key)
	if !ok || v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		slog.Error("Ignoring an invalid setting", slog.String("key", key), slog.String("value", v), slog.Int("default", def))
		return def
	}
	return n
}

// vethPair is a built, unnamed runtime and gateway namespace pair: veth,
// addresses, route, sysctls and egress rules for egressPort.
type vethPair struct {
	actor, gateway netns.Handle
	egressPort     uint16
}

func (p vethPair) close() {
	_ = p.actor.Close()
	_ = p.gateway.Close()
}

// netnsPool holds spare veth pairs. Its handles are what keeps a spare's
// namespaces alive; spares have no names.
type netnsPool struct {
	minSpares, maxSpares int

	mu     sync.Mutex
	spares []vethPair
	// egressPort is what the latest activation asked for, and so what the
	// refiller builds. Zero until the first activation.
	egressPort uint16

	startRefill sync.Once
	wake        chan struct{}
}

func newNetNSPool(minSpares, maxSpares int) *netnsPool {
	return &netnsPool{
		minSpares: min(minSpares, maxSpares),
		maxSpares: maxSpares,
		wake:      make(chan struct{}, 1),
	}
}

// setup names a spare pair after the actor, or builds one when there is none.
func (p *netnsPool) setup(ctx context.Context, cfg SandboxNetworkConfig) (_ *SandboxNetwork, retErr error) {
	if cfg.EgressPort == 0 {
		return nil, fmt.Errorf("actornet: atunnel egress port is required")
	}
	pair, ok := p.take(cfg.EgressPort)
	p.kickRefill()
	if !ok {
		var err error
		if pair, err = buildVethPair(ctx, cfg.EgressPort); err != nil {
			return nil, err
		}
	}
	defer func() {
		if retErr != nil {
			pair.close()
		}
	}()

	// runsc finds the actor's namespace by this name (see ocispec), and a
	// teardown that lost its handles finds both by name.
	actorNSName := nodepath.ActorNetNSName(cfg.ActorUID)
	if err := netns.Name(pair.actor, actorNSName); err != nil {
		return nil, err
	}
	gatewayNSName := SandboxGatewayNetNSName(cfg.ActorUID)
	if err := netns.Name(pair.gateway, gatewayNSName); err != nil {
		_ = netns.RemoveNamed(actorNSName)
		return nil, err
	}
	return &SandboxNetwork{
		ActorUID:     cfg.ActorUID,
		RuntimeNetNS: pair.actor,
		GatewayNetNS: pair.gateway,
		pool:         p,
		egressPort:   cfg.EgressPort,
	}, nil
}

// take pops a spare built for egressPort. Spares built for another port are
// deleted: the port is per worker, so they will not be asked for again.
func (p *netnsPool) take(egressPort uint16) (vethPair, bool) {
	p.mu.Lock()
	p.egressPort = egressPort
	var stale []vethPair
	var pair vethPair
	found := false
	for len(p.spares) > 0 && !found {
		last := p.spares[len(p.spares)-1]
		p.spares = p.spares[:len(p.spares)-1]
		if last.egressPort == egressPort {
			pair, found = last, true
		} else {
			stale = append(stale, last)
		}
	}
	p.mu.Unlock()
	for _, s := range stale {
		s.close()
	}
	return pair, found
}

// release removes the actor's names and keeps the pair for another actor.
// The pair is deleted instead when the pool is full or the pair cannot be
// returned to its built state, which is not an error: it is what happens
// without the pool.
func (p *netnsPool) release(ctx context.Context, network *SandboxNetwork) error {
	pair := vethPair{actor: network.RuntimeNetNS, gateway: network.GatewayNetNS, egressPort: network.egressPort}
	var errs error
	for _, name := range []string{nodepath.ActorNetNSName(network.ActorUID), SandboxGatewayNetNSName(network.ActorUID)} {
		if err := netns.RemoveNamed(name); err != nil {
			errs = errors.Join(errs, fmt.Errorf("while deleting netns %s: %w", name, err))
		}
	}
	if errs != nil || p.full() {
		pair.close()
		return errs
	}
	if err := recycleVethPair(ctx, pair); err != nil {
		slog.WarnContext(ctx, "Deleting a sandbox network rather than reusing it", slog.String("actorUID", network.ActorUID), slog.Any("err", err))
		pair.close()
		return nil
	}
	p.mu.Lock()
	if len(p.spares) >= p.maxSpares {
		p.mu.Unlock()
		pair.close()
		return nil
	}
	p.spares = append(p.spares, pair)
	p.mu.Unlock()
	return nil
}

func (p *netnsPool) full() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.spares) >= p.maxSpares
}

// recycleVethPair puts a pair an actor has used back the way buildVethPair
// left it, or fails if it cannot be trusted with another actor.
func recycleVethPair(ctx context.Context, pair vethPair) error {
	// A sandbox that outlived its teardown would share the next actor's
	// namespace.
	inUse, err := netns.UsedByOtherProcesses(pair.actor, pair.gateway)
	if err != nil {
		return err
	}
	if inUse {
		return errors.New("another process is still in the sandbox namespaces")
	}
	// Put back what keeps the actor in: the sysctls and egress rules. Neither
	// takes RTNL when nothing changed. A link the pair was not built with is
	// not something to put back, so such a pair is not reused.
	for _, ns := range []struct {
		handle netns.Handle
		links  []string
	}{
		{pair.actor, []string{"lo", ActorVethName}},
		{pair.gateway, []string{"lo", gatewayVethName}},
	} {
		if err := netns.Do(ctx, ns.handle, func(context.Context) error {
			if err := onlyLinks(ns.links...); err != nil {
				return err
			}
			return netns.SetSysctls(sandboxSysctls...)
		}); err != nil {
			return err
		}
	}
	if err := writeEgressRules(pair.gateway, pair.egressPort, true); err != nil {
		return err
	}
	// The previous actor's flows have the same addresses as the next actor's.
	// Best-effort: nf_conntrack_netlink may not be loaded, and a stale entry
	// can only redirect to the same atunnel port.
	if err := netns.Do(ctx, pair.gateway, func(context.Context) error {
		return netlink.ConntrackTableFlush(netlink.ConntrackTable)
	}); err != nil {
		slog.DebugContext(ctx, "Could not flush the gateway's conntrack table", slog.Any("err", err))
	}
	return addressVethPair(ctx, pair.actor, pair.gateway)
}

// onlyLinks fails unless the current namespace has exactly the named links.
func onlyLinks(names ...string) error {
	links, err := netlink.LinkList()
	if err != nil {
		return err
	}
	if len(links) != len(names) {
		return fmt.Errorf("found %d links, want %v", len(links), names)
	}
	for _, link := range links {
		if !slices.Contains(names, link.Attrs().Name) {
			return fmt.Errorf("found link %s, want only %v", link.Attrs().Name, names)
		}
	}
	return nil
}

// buildVethPair builds an unnamed pair the way SetupSandboxNetwork builds a
// named one.
func buildVethPair(ctx context.Context, egressPort uint16) (_ vethPair, retErr error) {
	actor, err := netns.New()
	if err != nil {
		return vethPair{}, fmt.Errorf("while creating the actor netns: %w", err)
	}
	defer func() {
		if retErr != nil {
			_ = actor.Close()
		}
	}()
	if err := netns.Do(ctx, actor, prepareNamespace); err != nil {
		return vethPair{}, err
	}
	gateway, err := netns.New()
	if err != nil {
		return vethPair{}, fmt.Errorf("while creating the gateway netns: %w", err)
	}
	defer func() {
		if retErr != nil {
			_ = gateway.Close()
		}
	}()
	if err := connectVethPair(ctx, actor, gateway); err != nil {
		return vethPair{}, err
	}
	if err := installEgressRules(gateway, egressPort); err != nil {
		return vethPair{}, err
	}
	return vethPair{actor: actor, gateway: gateway, egressPort: egressPort}, nil
}

// kickRefill has the refiller top the spares back up to minSpares, off the
// caller's path.
func (p *netnsPool) kickRefill() {
	if p.minSpares == 0 {
		return
	}
	p.startRefill.Do(func() { go p.refill() })
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

func (p *netnsPool) refill() {
	ctx := context.Background()
	for range p.wake {
		for {
			p.mu.Lock()
			port, need := p.egressPort, len(p.spares) < p.minSpares
			p.mu.Unlock()
			if !need {
				break
			}
			pair, err := buildVethPair(ctx, port)
			if err != nil {
				slog.WarnContext(ctx, "Could not build a spare sandbox network", slog.Any("err", err))
				break
			}
			p.mu.Lock()
			keep := len(p.spares) < p.maxSpares && port == p.egressPort
			if keep {
				p.spares = append(p.spares, pair)
			}
			p.mu.Unlock()
			if !keep {
				pair.close()
				break
			}
		}
	}
}
