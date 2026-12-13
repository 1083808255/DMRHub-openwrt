// SPDX-License-Identifier: AGPL-3.0-or-later
// DMRHub - Run a DMR network server in a single binary
// Copyright (C) 2023-2026 Jacob McSwain
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program. If not, see <https://www.gnu.org/licenses/>.
//
// The source code is available at <https://github.com/USA-RedDragon/DMRHub>

package upstream

import (
	"testing"
	"time"

	"github.com/USA-RedDragon/DMRHub/internal/config"
	"github.com/USA-RedDragon/DMRHub/internal/db/models"
	"github.com/USA-RedDragon/DMRHub/internal/dmr/dmrconst"
	"github.com/USA-RedDragon/dmrgo/v2/enums"
	"github.com/USA-RedDragon/dmrgo/v2/layer2"
	"github.com/USA-RedDragon/dmrgo/v2/layer2/pdu"
	"github.com/USA-RedDragon/dmrgo/v2/layer3"
	"github.com/USA-RedDragon/dmrgo/v2/transport/dmrd"
	dmrdsession "github.com/USA-RedDragon/dmrgo/v2/transport/dmrd/dmrdsession"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHostOf(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"master.brandmeister.network":         "master.brandmeister.network",
		"https://dmr.wakepc.cn":               "dmr.wakepc.cn",
		"http://dmr.wakepc.cn/":               "dmr.wakepc.cn",
		"https://dmr.wakepc.cn:62031":         "dmr.wakepc.cn",
		"  master.brandmeister.network  ":     "master.brandmeister.network",
		"dmr.example.org:62031":               "dmr.example.org",
		"[2001:db8::1]:62031":                 "2001:db8::1",
		"https://user:pw@dmr.example.org/path": "dmr.example.org",
	} {
		got, err := hostOf(in)
		require.NoError(t, err, in)
		assert.Equal(t, want, got, in)
	}
	for _, bad := range []string{"", "   ", "https://"} {
		_, err := hostOf(bad)
		assert.Error(t, err, bad)
	}
}

func TestBuildRewriteTable(t *testing.T) {
	cfg := &config.Upstreams{
		Enabled: true,
		Rewrites: []config.UpstreamRewrite{
			{Network: "BM", LocalTG: 91, UpstreamTG: 91},
			{Network: "BM", LocalTG: 310, UpstreamTG: 3101},
			{Network: "DMRPlus", LocalTG: 91, UpstreamTG: 91},
			{Network: "Off", LocalTG: 8, UpstreamTG: 8},
			{Network: "", LocalTG: 9, UpstreamTG: 9},
			{Network: "BM", LocalTG: 0, UpstreamTG: 7},
		},
	}
	active := map[string]struct{}{"BM": {}, "DMRPlus": {}}
	table := buildRewriteTable(cfg, active)

	bm := table.outboundTargets(91)
	require.Len(t, bm, 2, "local TG 91 goes to two networks")
	assert.Equal(t, rewriteTarget{network: "BM", tg: 91}, bm[0])
	assert.Equal(t, rewriteTarget{network: "DMRPlus", tg: 91}, bm[1])
	assert.Equal(t, []rewriteTarget{{network: "BM", tg: 3101}}, table.outboundTargets(310))
	assert.Equal(t, []rewriteTarget{{network: "", tg: 9}}, table.outboundTargets(9))
	assert.Empty(t, table.outboundTargets(8), "a rule for a disabled network is ignored")
	assert.Empty(t, table.outboundTargets(7), "a rule with a zero local TG is ignored")

	tg, ok := table.inboundLocal("BM", 3101)
	require.True(t, ok)
	assert.Equal(t, uint(310), tg)
	tg, ok = table.inboundLocal("DMRPlus", 3101)
	require.False(t, ok, "the BM rewrite does not apply to DMRPlus")
	assert.Equal(t, uint(0), tg)
	tg, ok = table.inboundLocal("BM", 9)
	require.True(t, ok, "a rule with no network applies to every network")
	assert.Equal(t, uint(9), tg)

	subs := table.subscribedLocal()
	assert.ElementsMatch(t, []uint{91, 310, 9}, subs)
}

func TestBuildRewriteTableNil(t *testing.T) {
	table := buildRewriteTable(nil, nil)
	assert.Empty(t, table.outboundTargets(1))
	_, ok := table.inboundLocal("BM", 1)
	assert.False(t, ok)
	assert.False(t, table.private, "no network takes private calls")
}

// TestBuildRewriteTableDirection checks that a rule only carries calls the
// way its direction says, and that an empty direction still means both.
func TestBuildRewriteTableDirection(t *testing.T) {
	t.Parallel()
	cfg := &config.Upstreams{
		Enabled: true,
		Rewrites: []config.UpstreamRewrite{
			{Network: "BM", LocalTG: 91, UpstreamTG: 91, Direction: "out"},
			{Network: "BM", LocalTG: 310, UpstreamTG: 3101, Direction: "in"},
			{Network: "BM", LocalTG: 320, UpstreamTG: 3201},
			{Network: "", LocalTG: 330, UpstreamTG: 3301, Direction: "in"},
			{Network: "", LocalTG: 340, UpstreamTG: 3401, Direction: "out"},
		},
	}
	table := buildRewriteTable(cfg, map[string]struct{}{"BM": {}})

	assert.Equal(t, []rewriteTarget{{network: "BM", tg: 91}}, table.outboundTargets(91), "out goes up")
	_, ok := table.inboundLocal("BM", 91)
	assert.False(t, ok, "out does not come down")

	assert.Empty(t, table.outboundTargets(310), "in does not go up")
	tg, ok := table.inboundLocal("BM", 3101)
	require.True(t, ok, "in comes down")
	assert.Equal(t, uint(310), tg)

	assert.Equal(t, []rewriteTarget{{network: "BM", tg: 3201}}, table.outboundTargets(320), "an empty direction is both")
	tg, ok = table.inboundLocal("BM", 3201)
	require.True(t, ok)
	assert.Equal(t, uint(320), tg)

	assert.Empty(t, table.outboundTargets(330), "in with no network does not go up")
	tg, ok = table.inboundLocal("DMRPlus", 3301)
	require.True(t, ok, "in with no network comes down from any network")
	assert.Equal(t, uint(330), tg)

	assert.Equal(t, []rewriteTarget{{network: "", tg: 3401}}, table.outboundTargets(340))
	_, ok = table.inboundLocal("BM", 3401)
	assert.False(t, ok, "out with no network does not come down")

	assert.ElementsMatch(t, []uint{91, 320, 340}, table.subscribedLocal(),
		"a rule that only comes down needs no subscription")
}

// TestPrivateCallsFollowTheEnabledNetworks checks that a private call goes
// to the networks that are on, even when no rewrite rule exists: a private
// call names a radio, not a talkgroup.
func TestPrivateCallsFollowTheEnabledNetworks(t *testing.T) {
	t.Parallel()
	cfg := &config.Upstreams{Enabled: true, Networks: []config.UpstreamNetwork{{Name: "BM", Enabled: true}}}
	assert.True(t, buildRewriteTable(cfg, map[string]struct{}{"BM": {}}).private)
	assert.False(t, buildRewriteTable(cfg, nil).private, "a gateway with no network carries no private call")
	assert.False(t, buildRewriteTable(nil, nil).private)
}

func TestLoopbackGuard(t *testing.T) {
	now := time.Unix(1000, 0)
	g := newLoopbackGuard(func() time.Time { return now })
	p := models.Packet{Src: 1234567, StreamID: 42, Slot: true, Dst: 91}

	assert.False(t, g.holds("BM", p))
	g.note("BM", p)
	assert.True(t, g.holds("BM", p), "the stream is remembered for its source network")
	assert.False(t, g.holds("DMRPlus", p), "it may still go to another network")

	other := p
	other.Dst = 92
	assert.False(t, g.holds("BM", other), "a different talkgroup is a different stream")

	now = now.Add(guardTTL - time.Second)
	assert.True(t, g.holds("BM", p))
	now = now.Add(2 * time.Second)
	assert.False(t, g.holds("BM", p), "the guard forgets streams after its TTL")
}

func TestLoopbackGuardPrune(t *testing.T) {
	now := time.Unix(1000, 0)
	g := newLoopbackGuard(func() time.Time { return now })
	for i := range guardMaxStreams + 2 {
		g.note("BM", models.Packet{Src: uint(i + 1), StreamID: 42, Dst: 91})
	}
	now = now.Add(guardTTL + time.Second)
	g.note("BM", models.Packet{Src: 99999, StreamID: 42, Dst: 91})
	g.mu.Lock()
	defer g.mu.Unlock()
	assert.LessOrEqual(t, len(g.streams), guardMaxStreams, "old streams are pruned")
}

// callPackets returns the bursts of a group voice call on talkgroup tg from
// src: the Voice LC Header, the voice bursts of superframes superframes and
// the Terminator with LC.
func callPackets(t *testing.T, tg, src uint, superframes int) []models.Packet {
	t.Helper()
	lc, err := pdu.NewVoiceLCBytes(true, uint32(tg), uint32(src), layer3.ServiceOptions{IsOpenVoiceCallMode: true, PriorityLevel: 2})
	require.NoError(t, err)
	vt, err := layer2.NewVoiceTransmitter(&layer2.VoiceTransmitterOptions{
		LC:        pdu.DecodeFullLinkControlBytes(lc),
		ColorCode: 1,
		Source:    layer2.SyncSourceMS,
	})
	require.NoError(t, err)
	pkt := func(raw layer2.RawBurst, ft dmrconst.FrameType, v uint) models.Packet {
		return models.Packet{
			Signature: string(dmrconst.CommandDMRD), Src: src, Dst: tg, GroupCall: true,
			StreamID: 77, FrameType: ft, DTypeOrVSeq: v, DMRData: raw,
		}
	}
	slots := make([][9]byte, layer2.VoiceSlotsPerBurst*layer2.VoiceBurstsPerSuperframe*superframes)
	bursts, err := vt.AddSlots(slots...)
	require.NoError(t, err)
	require.Len(t, bursts, layer2.VoiceBurstsPerSuperframe*superframes)
	out := make([]models.Packet, 0, len(bursts)+2)
	out = append(out, pkt(vt.Header(), dmrconst.FrameDataSync, uint(enums.DataTypeVoiceLCHeader)))
	for i, raw := range bursts {
		ft := dmrconst.FrameVoice
		if i%layer2.VoiceBurstsPerSuperframe == 0 {
			ft = dmrconst.FrameVoiceSync
		}
		out = append(out, pkt(raw, ft, uint(i%layer2.VoiceBurstsPerSuperframe)))
	}
	return append(out, pkt(vt.Terminator(), dmrconst.FrameDataSync, uint(enums.DataTypeTerminatorWithLC)))
}

// fullLCOf returns the LC of a Voice LC Header or Terminator with LC burst.
func fullLCOf(t *testing.T, p models.Packet) pdu.LCBytes {
	t.Helper()
	dt := enums.DataType(p.DTypeOrVSeq & 0xF)
	cw, ok := layer2.RawBurst(p.DMRData).MMDVMHostPayload(dt)
	require.True(t, ok, "data type %d: the LC does not pass its check", dt)
	return pdu.LCBytes(cw[:9])
}

// embeddedLCOf joins the embedded fragments of the voice bursts of one
// superframe, and returns ok false when they do not decode.
func embeddedLCOf(t *testing.T, bursts []models.Packet) (pdu.LCBytes, bool) {
	t.Helper()
	var frag [4][4]byte
	var got uint8
	for _, p := range bursts {
		pos := p.DTypeOrVSeq
		if pos < 1 || pos > 4 {
			continue
		}
		frag[pos-1] = layer2.RawBurst(p.DMRData).EmbeddedData()
		got |= 1 << (pos - 1)
	}
	if got != 0xF {
		return pdu.LCBytes{}, false
	}
	lc, res := layer2.DecodeEmbeddedLC(frag)
	return lc, !res.Uncorrectable
}

// TestLCRewriteEgress checks that a group call that goes to an upstream names
// the upstream talkgroup in its Voice LC Header, in its embedded fragments and
// in its Terminator with LC, and that the ingress side names the local
// talkgroup again.
func TestLCRewriteEgress(t *testing.T) {
	t.Parallel()
	now := time.Unix(1000, 0)
	r := newLCRewriter(func() time.Time { return now })
	in := callPackets(t, 100, 1000001, 2)

	up := make([]models.Packet, len(in))
	for i := range in {
		up[i] = r.rewrite(in[i], "BM", 100, 88888)
		assert.Equal(t, uint(100), up[i].Dst, "burst %d: the DMRD header is left to the caller", i)
	}

	for _, i := range []int{0, len(in) - 1} {
		lc := fullLCOf(t, up[i])
		group, target, source, ok := lc.Call()
		require.True(t, ok, "burst %d", i)
		assert.True(t, group, "burst %d", i)
		assert.Equal(t, uint(88888), uint(target), "burst %d names the upstream talkgroup", i)
		assert.Equal(t, uint(1000001), uint(source), "burst %d keeps the source", i)
	}

	// Burst A of a superframe carries no fragment, and the fragments of the
	// two superframes carry the LC with the upstream talkgroup.
	assert.Equal(t, in[1].DMRData, up[1].DMRData, "burst A carries no LC fragment")
	for _, s := range [][2]int{{2, 5}, {8, 11}} {
		lc, ok := embeddedLCOf(t, up[s[0]:s[1]+1])
		require.True(t, ok, "the fragments of the superframe decode")
		_, target, source, ok := lc.Call()
		require.True(t, ok)
		assert.Equal(t, uint(88888), uint(target), "the embedded LC names the upstream talkgroup")
		assert.Equal(t, uint(1000001), uint(source))
	}

	// The ingress side of another link names the local talkgroup again.
	back := newLCRewriter(func() time.Time { return now })
	down := make([]models.Packet, len(up))
	for i := range up {
		down[i] = back.rewrite(up[i], "BM", 88888, 100)
	}
	for _, i := range []int{0, len(down) - 1} {
		lc := fullLCOf(t, down[i])
		assert.Equal(t, uint(100), uint(mustTarget(t, lc)), "burst %d names the local talkgroup again", i)
		assert.Equal(t, uint(1000001), uint(mustSource(t, lc)))
	}
	for _, s := range [][2]int{{2, 5}, {8, 11}} {
		lc, ok := embeddedLCOf(t, down[s[0]:s[1]+1])
		require.True(t, ok)
		assert.Equal(t, uint(100), uint(mustTarget(t, lc)), "the embedded LC names the local talkgroup again")
	}
}

// TestLCRewriteLearnsFromFragments checks that a stream whose Voice LC Header
// was lost is learned from the fragments of a superframe, and that the whole
// next superframe is rewritten.
func TestLCRewriteLearnsFromFragments(t *testing.T) {
	t.Parallel()
	now := time.Unix(1000, 0)
	r := newLCRewriter(func() time.Time { return now })
	in := callPackets(t, 100, 1000001, 2)
	// The bursts of the first superframe come without their header, so the
	// rewriter cannot know the LC yet.
	for i := 1; i <= 6; i++ {
		assert.Equal(t, in[i], r.rewrite(in[i], "BM", 100, 88888), "burst %d comes before the LC is known", i)
	}
	first := in[2:6]
	lc, ok := embeddedLCOf(t, first)
	require.True(t, ok)
	assert.Equal(t, uint(100), uint(mustTarget(t, lc)), "the first superframe still names the local talkgroup")

	// The second superframe names the upstream talkgroup.
	out := make([]models.Packet, 0, 6)
	for i := 7; i <= 12; i++ {
		out = append(out, r.rewrite(in[i], "BM", 100, 88888))
	}
	lc, ok = embeddedLCOf(t, out[1:5])
	require.True(t, ok)
	assert.Equal(t, uint(88888), uint(mustTarget(t, lc)), "the second superframe names the upstream talkgroup")
}

func mustTarget(t *testing.T, lc pdu.LCBytes) uint32 {
	t.Helper()
	_, target, _, ok := lc.Call()
	require.True(t, ok)
	return target
}

func mustSource(t *testing.T, lc pdu.LCBytes) uint32 {
	t.Helper()
	_, _, source, ok := lc.Call()
	require.True(t, ok)
	return source
}

// TestLCRewriteLeavesOtherFragments checks that a fragment that is not the one
// of the call's LC, such as one of a talker alias, is left as it is.
func TestLCRewriteLeavesOtherFragments(t *testing.T) {
	t.Parallel()
	now := time.Unix(1000, 0)
	r := newLCRewriter(func() time.Time { return now })
	in := callPackets(t, 100, 1000001, 1)
	r.rewrite(in[0], "BM", 100, 88888)

	p := in[3]
	raw := layer2.RawBurst(p.DMRData)
	raw.SetEmbeddedData([4]byte{0xAA, 0xBB, 0xCC, 0xDD})
	p.DMRData = raw
	assert.Equal(t, p, r.rewrite(p, "BM", 100, 88888))
}

// TestLCRewriteIgnoresAnotherCall checks that a burst of a call that is not
// the one of the rewrite is left as it is.
func TestLCRewriteIgnoresAnotherCall(t *testing.T) {
	t.Parallel()
	now := time.Unix(1000, 0)
	r := newLCRewriter(func() time.Time { return now })
	for _, p := range callPackets(t, 100, 1000001, 1) {
		assert.Equal(t, p, r.rewrite(p, "BM", 101, 88888), "another talkgroup")
		assert.Equal(t, p, r.rewrite(p, "BM", 100, 100), "the same talkgroup")
	}
}

func TestBuildRPTCAndNewPeer(t *testing.T) {
	n := &config.UpstreamNetwork{
		Name:        "BM",
		ID:          1234567,
		Password:    "secret",
		Callsign:    "DMRHUB",
		RXFrequency: 438800000,
		TXFrequency: 438800000,
		ColorCode:   1,
		Slots:       3,
		Options:     "TS2=91",
	}
	raw, err := buildRPTC(dmrd.DialectMMDVM, n)
	require.NoError(t, err)
	require.Len(t, raw, 302)

	c, err := dmrd.MMDVMConfigOf(raw)
	require.NoError(t, err)
	assert.Equal(t, n.ID, c.ID())
	assert.Equal(t, []byte("DMRHUB"), c.Callsign())
	rx, err := c.RXFrequency()
	require.NoError(t, err)
	assert.Equal(t, n.RXFrequency, rx)
	cc, err := c.ColorCode()
	require.NoError(t, err)
	assert.Equal(t, enums.ColorCode(1), cc)
	// A zero power reads as a transmitter that cannot send, and a master
	// may refuse a repeater that claims none, so the login names ten watts.
	power, err := c.Power()
	require.NoError(t, err)
	assert.Equal(t, uint8(10), power)
	slots, err := c.Slots()
	require.NoError(t, err)
	assert.Equal(t, uint8(3), slots)
	// The text fields carry the DMRGateway-style defaults: masters such as
	// BrandMeister refuse a login whose location, description, URL or
	// software fields are blank, and the position must parse as a number.
	assert.Equal(t, []byte("20250828"), c.SoftwareID())
	lat := c.Latitude()
	assert.Equal(t, []byte("+29.6800"), lat)
	lon := c.Longitude()
	assert.Equal(t, []byte("+106.5900"), lon)

	peer, err := dmrdsession.NewPeer(&dmrdsession.PeerConfig{
		Dialect:  dmrd.DialectMMDVM,
		ID:       n.ID,
		Password: []byte(n.Password),
		Config:   raw,
		Options:  []byte(n.Options),
	})
	require.NoError(t, err, "the generated RPTC must be accepted by the peer state machine")
	assert.NotNil(t, peer)

	hbrp, err := buildRPTC(dmrd.DialectHBRP, n)
	require.NoError(t, err)
	require.Len(t, hbrp, 306)
	_, err = dmrdsession.NewPeer(&dmrdsession.PeerConfig{
		Dialect: dmrd.DialectHBRP,
		ID:      n.ID,
		Config:  hbrp,
	})
	require.NoError(t, err, "the generated HBRP config must be accepted too")
}
