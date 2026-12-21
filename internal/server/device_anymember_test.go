package server

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nkeys"
	"github.com/stretchr/testify/require"

	"github.com/taigrr/crush/internal/pairing"
)

// connectMember dials a member's websocket with only what pairing gave
// the phone: its seed, the pins, and the member's advertised URL.
func connectMember(t *testing.T, key ed25519.PrivateKey, poll pairing.PollResponse, nodeID, url string, opts ...nats.Option) (*nats.Conn, error) {
	t.Helper()
	kp, err := nkeys.FromRawSeed(nkeys.PrefixByteUser, key.Seed())
	require.NoError(t, err)
	user, err := kp.PublicKey()
	require.NoError(t, err)
	tlsCfg, err := pairing.TrustedTLSConfig(toBytes(poll.CACerts), toBytes(poll.CAFPs), nodeID)
	require.NoError(t, err)
	base := []nats.Option{
		nats.SetCustomDialer(testHostDialer{}), nats.Secure(tlsCfg), nats.Nkey(user, kp.Sign),
		nats.NoReconnect(), nats.Timeout(3 * time.Second), nats.CustomInboxPrefix("_INBOX." + poll.Device.DeviceID),
	}
	return nats.Connect(url, append(base, opts...)...)
}

func pollMember(t *testing.T, poll pairing.PollResponse, nodeID string) pairing.MemberInfo {
	t.Helper()
	for _, m := range poll.Members {
		if m.NodeID == nodeID {
			return m
		}
	}
	t.Fatalf("member %s missing from %+v", nodeID, poll.Members)
	return pairing.MemberInfo{}
}

// TestDeviceUsesAnyMemberAsEntry: a phone paired through A lists every
// member in the poll, authenticates to B while A is down, and B's info
// reply hands it every member's device URLs.
func TestDeviceUsesAnyMemberAsEntry(t *testing.T) {
	isolateHome(t)
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	a, ac := newClusterTestServerListeners(t, "", ":"+portString(t, freeTCPAddr(t)))
	bWS := ":" + portString(t, freeTCPAddr(t))
	b, bc := newClusterTestServerListeners(t, "", bWS)
	pairServersWithHosts(t, ctx, a, b, ac, bc, "a.phone.test", "b.phone.test")
	aID, bID := a.cluster.Identity().ID, b.cluster.Identity().ID

	// B's gate binds once a device exists anywhere; wait until A knows
	// B's bound port before the poll, as a real pairing would race.
	key := newDeviceKey(t)
	poll := pairFlowA(t, a, ac, key)
	wantB := "wss://b.phone.test:" + portString(t, bWS)
	require.Eventually(t, func() bool {
		info := memberInfo(t, a, bID)
		return len(info.NATSURLs) == 1 && info.NATSURLs[0] == wantB
	}, 15*time.Second, 20*time.Millisecond)

	// The poll lists both members with keys and websocket URLs.
	require.Len(t, poll.Members, 2)
	pa := pollMember(t, poll, aID)
	require.Equal(t, devicePortsAdvertised, pa.DevicePorts)
	require.NotEmpty(t, pa.NodePub)
	require.Equal(t, []string{"wss://a.phone.test:" + portString(t, a.pairing.wsAddr)}, pa.NATSURLs)
	require.Len(t, pa.NATSEndpoints, len(pa.NATSURLs))
	pb := pollMember(t, poll, bID)
	require.NotEmpty(t, pb.NodePub)
	require.Equal(t, devicePortsAdvertised, pb.DevicePorts)

	// B has the record from replication; take A down entirely.
	id := poll.Device.DeviceID
	require.Eventually(t, func() bool { _, ok := b.pairing.reg.Get(id); return ok }, 15*time.Second, 50*time.Millisecond)
	a.stopMesh()
	require.NoError(t, a.cluster.Stop(context.Background()))

	var nc *nats.Conn
	require.Eventually(t, func() bool {
		var err error
		nc, err = connectMember(t, key, poll, bID, wantB)
		return err == nil
	}, 15*time.Second, 100*time.Millisecond, "B refused a device paired on A")
	t.Cleanup(nc.Close)

	msg, err := nc.Request(subjClientRoot+id+"."+verbInfo, []byte(`{"v":1}`), 5*time.Second)
	require.NoError(t, err)
	var info infoReply
	require.NoError(t, json.Unmarshal(msg.Data, &info))
	require.Equal(t, bID, info.NodeID)
	require.Equal(t, id, info.DeviceID)
	require.Contains(t, info.Features, featureMembers)
	got := map[string]pairing.MemberInfo{}
	for _, m := range info.Members {
		got[m.NodeID] = m
	}
	require.Len(t, got, 2)
	require.Equal(t, []string{wantB}, got[bID].NATSURLs)
	require.Equal(t, pa.NATSURLs, got[aID].NATSURLs, "B still lists A's last advertised URLs")
	require.Equal(t, pa.NodePub, got[aID].NodePub)
}

// TestRevokeOnAnyMemberClosesEverywhere: a device paired via A and
// connected to A is cut off when B revokes it, and neither member
// accepts it again.
func TestRevokeOnAnyMemberClosesEverywhere(t *testing.T) {
	isolateHome(t)
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	a, ac := newClusterTestServerListeners(t, "", ":"+portString(t, freeTCPAddr(t)))
	bWS := ":" + portString(t, freeTCPAddr(t))
	b, bc := newClusterTestServerListeners(t, "", bWS)
	pairServersWithHosts(t, ctx, a, b, ac, bc, "a.phone.test", "b.phone.test")
	aID, bID := a.cluster.Identity().ID, b.cluster.Identity().ID

	key := newDeviceKey(t)
	poll := pairFlowA(t, a, ac, key)
	id := poll.Device.DeviceID
	require.Eventually(t, func() bool { _, ok := b.pairing.reg.Get(id); return ok }, 15*time.Second, 50*time.Millisecond)
	aURL := "wss://a.phone.test:" + portString(t, a.pairing.wsAddr)
	bURL := "wss://b.phone.test:" + portString(t, bWS)

	closedA, closedB := make(chan struct{}), make(chan struct{})
	ncA, err := connectMember(t, key, poll, aID, aURL, nats.ClosedHandler(func(*nats.Conn) { close(closedA) }))
	require.NoError(t, err)
	t.Cleanup(ncA.Close)
	var ncB *nats.Conn
	require.Eventually(t, func() bool {
		ncB, err = connectMember(t, key, poll, bID, bURL, nats.ClosedHandler(func(*nats.Conn) { close(closedB) }))
		return err == nil
	}, 15*time.Second, 100*time.Millisecond)
	t.Cleanup(ncB.Close)

	_, err = bc.RevokeDevice(ctx, id)
	require.NoError(t, err)
	for name, ch := range map[string]chan struct{}{"A": closedA, "B": closedB} {
		select {
		case <-ch:
		case <-time.After(10 * time.Second):
			t.Fatalf("revoked device stayed connected to %s", name)
		}
	}
	require.Eventually(t, func() bool { d, ok := a.pairing.reg.Get(id); return ok && d.Revoked() }, 10*time.Second, 50*time.Millisecond)
	_, err = connectMember(t, key, poll, aID, aURL)
	require.Error(t, err)
	_, err = connectMember(t, key, poll, bID, bURL)
	require.Error(t, err)
}
