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
	"io/fs"
	"os"
	"os/exec"
	"slices"
	"testing"

	"github.com/google/nftables"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	"go.ate.dev/substrate/internal/netns"
	"go.ate.dev/substrate/internal/nodepath"
	"go.ate.dev/substrate/internal/roottest"
)

func netnsInode(t *testing.T, ns netns.Handle) uint64 {
	t.Helper()
	var st unix.Stat_t
	if err := unix.Fstat(int(ns), &st); err != nil {
		t.Fatal(err)
	}
	return st.Ino
}

// stripActorAddresses does what runsc does to eth0 when it takes it over.
func stripActorAddresses(t *testing.T, ns netns.Handle) {
	t.Helper()
	if err := netns.Do(context.Background(), ns, func(context.Context) error {
		eth0, err := netlink.LinkByName(ActorVethName)
		if err != nil {
			return err
		}
		if err := netlink.AddrDel(eth0, ActorVethAddr); err != nil {
			return err
		}
		return netlink.LinkSetDown(eth0)
	}); err != nil {
		t.Fatal(err)
	}
}

func TestPoolReusesAReleasedPair(t *testing.T) {
	roottest.Require(t, "creates network namespaces")
	ctx := context.Background()
	pool := newNetNSPool(0, 1)
	const first, second = "pool-reuse-first", "pool-reuse-second"

	a, err := pool.setup(ctx, SandboxNetworkConfig{ActorUID: first, Veth: true, EgressPort: testEgressPort})
	if err != nil {
		t.Fatal(err)
	}
	inode := netnsInode(t, a.RuntimeNetNS)
	stripActorAddresses(t, a.RuntimeNetNS)
	if err := CleanupSandboxNetwork(a); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{nodepath.ActorNetNSName(first), SandboxGatewayNetNSName(first)} {
		if _, err := os.Lstat("/run/netns/" + name); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s survived its actor's teardown: %v", name, err)
		}
	}

	b, err := pool.setup(ctx, SandboxNetworkConfig{ActorUID: second, Veth: true, EgressPort: testEgressPort})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { CleanupSandboxNetwork(b) })
	if got := netnsInode(t, b.RuntimeNetNS); got != inode {
		t.Errorf("second actor got a new namespace (inode %d, want %d)", got, inode)
	}
	named, err := netns.GetFromName(nodepath.ActorNetNSName(second))
	if err != nil {
		t.Fatalf("the second actor's name is missing: %v", err)
	}
	defer named.Close()
	if got := netnsInode(t, named); got != inode {
		t.Errorf("the second actor's name points at inode %d, want %d", got, inode)
	}
	// The address, link and route runsc took are back.
	if err := netns.Do(ctx, b.RuntimeNetNS, func(context.Context) error {
		eth0, err := netlink.LinkByName(ActorVethName)
		if err != nil {
			return err
		}
		if eth0.Attrs().Flags&unix.IFF_UP == 0 {
			return errors.New("eth0 is down")
		}
		addrs, err := netlink.AddrList(eth0, netlink.FAMILY_V4)
		if err != nil {
			return err
		}
		if len(addrs) != 1 || !addrs[0].IPNet.IP.Equal(ActorVethAddr.IP) {
			return errors.New("the actor address was not restored")
		}
		routes, err := netlink.RouteList(eth0, netlink.FAMILY_V4)
		if err != nil {
			return err
		}
		for _, r := range routes {
			if r.Gw.Equal(ActorVethGwIP) {
				return nil
			}
		}
		return errors.New("the default route was not restored")
	}); err != nil {
		t.Error(err)
	}
}

func TestPoolDoesNotReuseAPairAnotherProcessIsIn(t *testing.T) {
	roottest.Require(t, "creates network namespaces")
	ctx := context.Background()
	pool := newNetNSPool(0, 1)

	a, err := pool.setup(ctx, SandboxNetworkConfig{ActorUID: "pool-straggler-first", Veth: true, EgressPort: testEgressPort})
	if err != nil {
		t.Fatal(err)
	}
	inode := netnsInode(t, a.RuntimeNetNS)
	// A sandbox that outlives its teardown. The child inherits the namespace
	// of the locked thread that starts it.
	straggler := exec.Command("sleep", "60")
	if err := netns.Do(ctx, a.RuntimeNetNS, func(context.Context) error { return straggler.Start() }); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = straggler.Process.Kill()
		_ = straggler.Wait()
	})
	if err := CleanupSandboxNetwork(a); err != nil {
		t.Fatal(err)
	}

	b, err := pool.setup(ctx, SandboxNetworkConfig{ActorUID: "pool-straggler-second", Veth: true, EgressPort: testEgressPort})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { CleanupSandboxNetwork(b) })
	if netnsInode(t, b.RuntimeNetNS) == inode {
		t.Error("the next actor shares a namespace with a live process")
	}
}

func TestPoolDoesNotReuseAPairBuiltForAnotherPort(t *testing.T) {
	roottest.Require(t, "creates network namespaces")
	ctx := context.Background()
	pool := newNetNSPool(0, 1)

	a, err := pool.setup(ctx, SandboxNetworkConfig{ActorUID: "pool-port-first", Veth: true, EgressPort: testEgressPort})
	if err != nil {
		t.Fatal(err)
	}
	inode := netnsInode(t, a.RuntimeNetNS)
	if err := CleanupSandboxNetwork(a); err != nil {
		t.Fatal(err)
	}
	b, err := pool.setup(ctx, SandboxNetworkConfig{ActorUID: "pool-port-second", Veth: true, EgressPort: testEgressPort + 1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { CleanupSandboxNetwork(b) })
	if netnsInode(t, b.RuntimeNetNS) == inode {
		t.Error("a pair redirecting to the old port was reused")
	}
}

func TestPoolRestoresTheEgressRulesOfAReusedPair(t *testing.T) {
	roottest.Require(t, "creates network namespaces")
	ctx := context.Background()
	pool := newNetNSPool(0, 1)

	a, err := pool.setup(ctx, SandboxNetworkConfig{ActorUID: "pool-rules-first", Veth: true, EgressPort: testEgressPort})
	if err != nil {
		t.Fatal(err)
	}
	inode := netnsInode(t, a.GatewayNetNS)
	c, err := nftables.New(nftables.WithNetNSFd(int(a.GatewayNetNS)))
	if err != nil {
		t.Fatal(err)
	}
	c.DelTable(&nftables.Table{Family: nftables.TableFamilyIPv4, Name: "worker-actor"})
	if err := c.Flush(); err != nil {
		t.Fatal(err)
	}
	_ = c.CloseLasting()
	if err := CleanupSandboxNetwork(a); err != nil {
		t.Fatal(err)
	}

	b, err := pool.setup(ctx, SandboxNetworkConfig{ActorUID: "pool-rules-second", Veth: true, EgressPort: testEgressPort})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { CleanupSandboxNetwork(b) })
	if netnsInode(t, b.GatewayNetNS) != inode {
		t.Fatal("the pair was not reused")
	}
	c, err = nftables.New(nftables.WithNetNSFd(int(b.GatewayNetNS)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.CloseLasting() }()
	chains, err := c.ListChainsOfTableFamily(nftables.TableFamilyIPv4)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, chain := range chains {
		names = append(names, chain.Name)
	}
	slices.Sort(names)
	if want := []string{"disallowed-egress", "forward", "prerouting"}; !slices.Equal(names, want) {
		t.Errorf("reused gateway has IPv4 chains %v, want %v", names, want)
	}
}
