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
	"sync"
	"time"

	"github.com/USA-RedDragon/DMRHub/internal/db/models"
	"github.com/USA-RedDragon/DMRHub/internal/dmr/dmrconst"
	"github.com/USA-RedDragon/dmrgo/v2/enums"
	"github.com/USA-RedDragon/dmrgo/v2/layer2"
	"github.com/USA-RedDragon/dmrgo/v2/layer2/pdu"
)

const (
	// lcTTL is how long the LC of a stream is remembered. It matches the
	// loopback guard: a voice stream lasts a few seconds, and the fragments
	// of a superframe follow its Voice LC Header within one.
	lcTTL = 10 * time.Second
	// lcMaxStreams bounds the memory of the rewriter. When it is reached,
	// the streams that ended are pruned.
	lcMaxStreams = 1024
)

// lcKey identifies one transmission on one link. The network is part of it
// because two upstreams may map the same local talkgroup to different
// upstream talkgroups, and the fragments of a stream carry the talkgroup of
// the link they go to.
type lcKey struct {
	streamKey
	network string
}

// lcRewriter rewrites the talkgroup inside the Full Link Control of a group
// voice call. The Voice LC Header and the Terminator with LC carry the LC
// whole, and the voice bursts B to E carry it in four embedded fragments; a
// radio that decodes either shows the talkgroup the LC names. A gateway that
// rewrites only the DMRD header therefore leaves the talkgroup of this hub on
// the air, so the LC is rewritten with the header.
type lcRewriter struct {
	mu      sync.Mutex
	streams map[lcKey]*lcStream
	now     func() time.Time
}

// lcStream is the LC of one stream as it came in, and the fragments of the
// LC to send.
type lcStream struct {
	at   time.Time
	have bool
	lc   pdu.LCBytes
	// nextLC and nextOut are the LC a superframe completed before a Voice LC
	// Header named one, as it came in and as it goes out: it is used from the
	// next superframe on, so that no superframe is sent with only some of its
	// fragments rewritten.
	nextLC  pdu.LCBytes
	nextOut pdu.LCBytes
	hasNext bool
	orig    [4][4]byte
	cp      [4][4]byte
	asm     lcAssembler
}

// lcAssembler joins the embedded LC fragments of the voice bursts B to E of
// one superframe into the LC they carry.
type lcAssembler struct {
	frag [4][4]byte
	got  uint8
}

func newLCRewriter(now func() time.Time) *lcRewriter {
	return &lcRewriter{streams: make(map[lcKey]*lcStream), now: now}
}

// rewrite returns p with the talkgroup of the LC it carries changed from
// oldTG to newTG on the link of network. A burst that carries no LC of the
// call, such as a voice burst without a fragment of the LC, comes back
// unchanged.
func (r *lcRewriter) rewrite(p models.Packet, network string, oldTG, newTG uint) models.Packet {
	if r == nil || oldTG == newTG || newTG > dmrconst.MaxDMRAddress {
		return p
	}
	switch p.FrameType {
	case dmrconst.FrameDataSync:
		return r.rewriteFullLC(p, network, oldTG, newTG)
	case dmrconst.FrameVoice, dmrconst.FrameVoiceSync:
		return r.rewriteEmbedded(p, network, oldTG, newTG)
	default:
		return p
	}
}

// rewriteFullLC rewrites the LC of a Voice LC Header or a Terminator with LC
// and remembers it for the embedded fragments of the stream.
func (r *lcRewriter) rewriteFullLC(p models.Packet, network string, oldTG, newTG uint) models.Packet {
	dt := enums.DataType(p.DTypeOrVSeq & 0xF) //nolint:gosec // the low nibble is the data type
	if dt != enums.DataTypeVoiceLCHeader && dt != enums.DataTypeTerminatorWithLC {
		return p
	}
	raw := layer2.RawBurst(p.DMRData)
	cw, ok := raw.MMDVMHostPayload(dt)
	if !ok {
		return p
	}
	lc := pdu.LCBytes(cw[:9])
	out, ok := retarget(lc, oldTG, p.Src, newTG)
	if !ok {
		return p
	}
	code, err := out.Codeword(dt)
	if err != nil {
		return p
	}
	raw.SetBPTCPayload(code)
	p.DMRData = raw
	r.remember(p, network, lc, out)
	return p
}

// rewriteEmbedded rewrites the fragment of the call's LC that a voice burst
// carries, and leaves any other fragment, such as one of a talker alias, as
// it is. A stream whose Voice LC Header was lost is learned from the
// fragments themselves once a superframe carries the whole LC.
func (r *lcRewriter) rewriteEmbedded(p models.Packet, network string, oldTG, newTG uint) models.Packet {
	pos := p.DTypeOrVSeq
	if pos < 1 || pos > 4 {
		return p
	}
	raw := layer2.RawBurst(p.DMRData)
	d := raw.EmbeddedData()
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.streamLocked(lcKey{streamKey: keyOf(p), network: network})
	// A superframe goes out whole: an LC learned from the fragments of one
	// is used from the next superframe on, so that a radio never sees a
	// superframe with only some of its fragments rewritten.
	if pos == 1 && s.hasNext {
		s.put(s.nextLC, s.nextOut)
	}
	if lc, ok := s.asm.add(d, pos); ok && (!s.have || lc != s.lc) {
		if out, ok := retarget(lc, oldTG, p.Src, newTG); ok {
			s.nextLC, s.nextOut, s.hasNext = lc, out, true
		}
	}
	if !s.have || d != s.orig[pos-1] {
		return p
	}
	raw.SetEmbeddedData(s.cp[pos-1])
	p.DMRData = raw
	return p
}

// remember records the LC of the stream of p as it came in and as it goes
// out, so that the embedded fragments of the stream can be rewritten without
// a Voice LC Header.
func (r *lcRewriter) remember(p models.Packet, network string, lc, out pdu.LCBytes) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.streamLocked(lcKey{streamKey: keyOf(p), network: network}).put(lc, out)
}

// streamLocked returns the state of the stream, creating it when it is new.
// Callers must hold r.mu.
func (r *lcRewriter) streamLocked(k lcKey) *lcStream {
	s := r.streams[k]
	if s == nil {
		if len(r.streams) >= lcMaxStreams {
			r.pruneLocked()
		}
		s = &lcStream{}
		r.streams[k] = s
	}
	s.at = r.now()
	return s
}

// pruneLocked drops the streams that ended. Callers must hold r.mu.
func (r *lcRewriter) pruneLocked() {
	cutoff := r.now().Add(-lcTTL)
	for k, s := range r.streams {
		if s.at.Before(cutoff) {
			delete(r.streams, k)
		}
	}
}

// put records lc as the LC the stream came in with and builds the fragments
// of out, the LC with the talkgroup to send.
func (s *lcStream) put(lc, out pdu.LCBytes) {
	s.lc, s.have = lc, true
	s.hasNext = false
	s.orig = layer2.EncodeEmbeddedLC(lc)
	s.cp = layer2.EncodeEmbeddedLC(out)
}

// retarget returns lc with the talkgroup oldTG of source src replaced by
// newTG, and false when lc is not the group voice LC of that call.
func retarget(lc pdu.LCBytes, oldTG, src, newTG uint) (pdu.LCBytes, bool) {
	group, target, source, ok := lc.Call()
	if !ok || !group || uint(target) != oldTG || uint(source) != src {
		return lc, false
	}
	out := lc
	if err := out.SetAddresses(uint32(newTG), source); err != nil { //nolint:gosec // newTG <= MaxDMRAddress
		return lc, false
	}
	return out, true
}

// add adds the fragment d of the voice burst at position pos, 1 for B to 4
// for E. At E of a superframe whose four fragments it has, it returns the LC
// they carry, with ok true when the LC passes its 5-bit checksum.
func (a *lcAssembler) add(d [4]byte, pos uint) (pdu.LCBytes, bool) {
	if pos < 1 || pos > 4 {
		return pdu.LCBytes{}, false
	}
	if pos == 1 {
		a.got = 0
	}
	a.frag[pos-1] = d
	a.got |= 1 << (pos - 1)
	if pos != 4 || a.got != 0xF {
		return pdu.LCBytes{}, false
	}
	a.got = 0
	lc, res := layer2.DecodeEmbeddedLC(a.frag)
	if res.Uncorrectable {
		return pdu.LCBytes{}, false
	}
	return lc, true
}
