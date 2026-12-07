package main

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"math"
	"math/cmplx"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseCSIMONStats(t *testing.T) {
	sample := `CSI Monitor: 1
Number of clients: 1

Aggregate Statistics
------------------------
null_frm_cnt 5764 xfer_to_usr_cnt 0 xfer_to_ddr_cnt 0 ack_fail_cnt 52
rec_ovfl_cnt 0 xfer_to_ddr_fail_cnt 5453 xfer_to_usr_fail_cnt 0

Per-client Statistics
------------------------
aa:bb:cc:11:22:01	 monitor_interval 200 milliseconds
null_frm_cnt 63 xfer_to_ddr_cnt 0 ack_fail_cnt 4
`
	st := parseCSIMONStats(sample)
	if st.nullCnt != 5764 || st.ddrCnt != 0 || st.ddrFailCnt != 5453 || st.ackFailCnt != 52 {
		t.Fatalf("unexpected stats: %+v", st)
	}
}

func TestRadarScoringAndReplay(t *testing.T) {
	// Basic sanity: constant frames yield zero score
	var rawRing, smRing [radarMaxWindow]radarFrame
	for i := 0; i < 20; i++ {
		for k := 0; k < 14; k++ {
			rawRing[i].a0[k] = 1.0 / math.Sqrt(14)
			rawRing[i].a1[k] = 1.0 / math.Sqrt(14)
			rawRing[i].pdiff[k] = 0.5
		}
		smRing[i] = rawRing[i]
	}
	f := computeRadarFeatures(&rawRing, &smRing, 20, 20)
	sc := scoreRadarFeatures(f, defaultRadarBaseline())
	if sc != 0 {
		t.Fatalf("expected 0 score on constant CSI, got %.2f (feats=%v)", sc, f)
	}

	// Optional replay against recorded real-world JSONL datasets when CSI_REPLAY_DIR is set
	dir := os.Getenv("CSI_REPLAY_DIR")
	if dir == "" {
		return
	}
	type rawRec struct {
		TsMs int64     `json:"ts_ms"`
		IQ   [56]int16 `json:"iq"`
	}
	load := func(name string) []radarFrame {
		fp, err := os.Open(filepath.Join(dir, name+".jsonl"))
		if err != nil {
			t.Fatalf("open %s: %v", name, err)
		}
		defer fp.Close()
		var out []radarFrame
		scanner := bufio.NewScanner(fp)
		for scanner.Scan() {
			var r rawRec
			if err := json.Unmarshal(scanner.Bytes(), &r); err != nil {
				continue
			}
			var h0, h1 [14]complex128
			var a0, a1 [14]float64
			var n0sq, n1sq float64
			for i := 0; i < 28; i++ {
				z := complex(float64(r.IQ[i*2]), float64(r.IQ[i*2+1]))
				sc := i / 2
				if i%2 == 0 {
					h0[sc] = z
					amp := cmplx.Abs(z)
					a0[sc] = amp
					n0sq += amp * amp
				} else {
					h1[sc] = z
					amp := cmplx.Abs(z)
					a1[sc] = amp
					n1sq += amp * amp
				}
			}
			n0, n1 := math.Sqrt(n0sq), math.Sqrt(n1sq)
			if n0 < 1 || n1 < 1 {
				continue
			}
			var fr radarFrame
			fr.ts = time.UnixMilli(r.TsMs)
			for k := 0; k < 14; k++ {
				fr.a0[k] = a0[k] / n0
				fr.a1[k] = a1[k] / n1
				fr.pdiff[k] = cmplx.Phase(h1[k] * cmplx.Conj(h0[k]))
			}
			out = append(out, fr)
		}
		return out
	}

	evalFeats := func(frs []radarFrame) (tsSec []float64, feats [][6]float64) {
		var rawR, smR [radarMaxWindow]radarFrame
		idx, ln := 0, 0
		t0 := frs[0].ts
		for _, fr := range frs {
			rawR[idx] = fr
			idx = (idx + 1) % radarMaxWindow
			if ln < radarMaxWindow {
				ln++
			}
			m := 3
			if ln < m {
				m = ln
			}
			var sm radarFrame
			sm.ts = fr.ts
			for k := 0; k < 14; k++ {
				var s0, s1, sx, sy float64
				for j := 0; j < m; j++ {
					slot := (idx - 1 - j + radarMaxWindow) % radarMaxWindow
					s0 += rawR[slot].a0[k]
					s1 += rawR[slot].a1[k]
					ph := rawR[slot].pdiff[k]
					sx += math.Cos(ph)
					sy += math.Sin(ph)
				}
				sm.a0[k] = s0 / float64(m)
				sm.a1[k] = s1 / float64(m)
				sm.pdiff[k] = math.Atan2(sy, sx)
			}
			smR[(idx-1+radarMaxWindow)%radarMaxWindow] = sm
			if ln >= 20 {
				tsSec = append(tsSec, fr.ts.Sub(t0).Seconds())
				feats = append(feats, computeRadarFeatures(&rawR, &smR, idx, 20))
			}
		}
		return
	}

	eTs, eFeats := evalFeats(load("empty"))
	var pureEmpty [][6]float64
	for i, tSec := range eTs {
		if tSec >= 15.0 {
			pureEmpty = append(pureEmpty, eFeats[i])
		}
	}
	var base RadarBaseline
	col := make([]float64, len(pureEmpty))
	for c := 0; c < 6; c++ {
		for i := range pureEmpty {
			col[i] = pureEmpty[i][c]
		}
		med := pctFloat64(col, 50)
		iqr := pctFloat64(col, 75) - pctFloat64(col, 25)
		if floor := radarIQRFloor(med); iqr < floor {
			iqr = floor
		}
		base.Med[c] = math.Round(med*10000) / 10000
		base.IQR[c] = math.Round(iqr*10000) / 10000
	}
	eScores := make([]float64, len(pureEmpty))
	for i, fv := range pureEmpty {
		eScores[i] = scoreRadarFeatures(fv, base)
	}
	micro := math.Round(math.Max(math.Max(pctFloat64(eScores, 99)*1.45, pctFloat64(eScores, 100)*1.3), 3.5)*10) / 10
	motion := math.Round(math.Max(micro*2.5, 12.0)*10) / 10
	t.Logf("Go baseline=%+v micro=%.1f motion=%.1f", base, micro, motion)
	t.Logf("EMPTY  p50=%.2f p99=%.2f max=%.2f", pctFloat64(eScores, 50), pctFloat64(eScores, 99), pctFloat64(eScores, 100))

	cfg := RadarConfig{IntervalMs: 200, MicroThresh: micro, MotionThresh: motion, ConfirmSec: 2, HoldSec: 30}
	simFSM := func(ts []float64, scores []float64, startOcc bool) (occPct float64, wakeSec float64, drops int) {
		re := newRadarEngine()
		t0 := time.Unix(1700000000, 0)
		if startOcc {
			re.occupied = true
			re.occUntil = t0.Add(time.Duration(cfg.HoldSec) * time.Second)
		}
		wakeSec = -1
		occCnt := 0
		for i, sc := range scores {
			now := t0.Add(time.Duration(ts[i] * float64(time.Second)))
			changed, _, toS, _, _ := re.evalPresenceFSM(sc, cfg, now)
			if changed && toS == "occupied" && wakeSec < 0 {
				wakeSec = ts[i] - ts[0]
			}
			if changed && toS == "empty" {
				drops++
			}
			if re.occupied {
				occCnt++
			}
		}
		return 100 * float64(occCnt) / float64(len(scores)), wakeSec, drops
	}

	var pureEmptyTs []float64
	for _, tSec := range eTs {
		if tSec >= 15.0 {
			pureEmptyTs = append(pureEmptyTs, tSec)
		}
	}
	eOcc, _, _ := simFSM(pureEmptyTs, eScores, false)

	sTs, sFeats := evalFeats(load("seated"))
	sScores := make([]float64, len(sFeats))
	sHitMicro, sHitMotion := 0, 0
	for i, fv := range sFeats {
		sc := scoreRadarFeatures(fv, base)
		sScores[i] = sc
		if sc >= micro {
			sHitMicro++
		}
		if sc >= motion {
			sHitMotion++
		}
	}
	sOccHold, _, sDrops := simFSM(sTs, sScores, true)
	t.Logf("SEATED p50=%.2f p75=%.2f max=%.2f (>micro=%.1f%% >motion=%.1f%% hold=%.1f%% drops=%d)",
		pctFloat64(sScores, 50), pctFloat64(sScores, 75), pctFloat64(sScores, 100),
		100*float64(sHitMicro)/float64(len(sScores)), 100*float64(sHitMotion)/float64(len(sScores)),
		sOccHold, sDrops)

	mTs, mFeats := evalFeats(load("moving"))
	mScores := make([]float64, len(mFeats))
	mHit := 0
	for i, fv := range mFeats {
		sc := scoreRadarFeatures(fv, base)
		mScores[i] = sc
		if sc >= motion {
			mHit++
		}
	}
	mOcc, mWake, _ := simFSM(mTs, mScores, false)
	t.Logf("MOVING p10=%.2f p50=%.2f max=%.2f (>motion=%.1f%% wake=%.2fs occ=%.1f%%)",
		pctFloat64(mScores, 10), pctFloat64(mScores, 50), pctFloat64(mScores, 100),
		100*float64(mHit)/float64(len(mScores)), mWake, mOcc)

	if pctFloat64(eScores, 100) >= micro || eOcc > 0 {
		t.Fatalf("empty room false trigger: max=%.2f micro=%.1f occ=%.1f%%", pctFloat64(eScores, 100), micro, eOcc)
	}
	if sDrops > 0 || sOccHold < 100.0 {
		t.Fatalf("seated hold dropped: occ=%.1f%% drops=%d", sOccHold, sDrops)
	}
	if sHitMicro == 0 || mHit < len(mScores) || mWake < 0 || mWake > 2.0 {
		t.Fatalf("unexpected detection drop: seated_micro=%d moving_hit=%d/%d wake=%.2fs", sHitMicro, mHit, len(mScores), mWake)
	}
}

func TestRadarFSMDecoupled(t *testing.T) {
	cfg := RadarConfig{IntervalMs: 200, MicroThresh: 3.5, MotionThresh: 12.0, ConfirmSec: 2, HoldSec: 30}
	re := newRadarEngine()
	now := time.Unix(1700000000, 0)

	// 1. Sustained slow drift (score 4..11) for 60s must NEVER wake empty -> occupied
	for i := 0; i < 300; i++ {
		now = now.Add(200 * time.Millisecond)
		sc := 4.0 + float64(i%8) // 4..11
		re.evalPresenceFSM(sc, cfg, now)
		if re.occupied {
			t.Fatalf("slow micro drift (%.1f) falsely woke empty at frame %d", sc, i)
		}
	}

	// 2. Strong walking motion (score 50) wakes within ~1.0s (2x fast-track)
	woke := false
	for i := 0; i < 10; i++ {
		now = now.Add(200 * time.Millisecond)
		if changed, _, toS, _, _ := re.evalPresenceFSM(50.0, cfg, now); changed && toS == "occupied" {
			woke = true
			break
		}
	}
	if !woke {
		t.Fatalf("strong motion failed to wake occupied within 2s")
	}

	// 3. Clustered seated micro-motion (1.0s burst every 20s) keeps occupied indefinitely
	for cycle := 0; cycle < 3; cycle++ {
		for i := 0; i < 95; i++ { // 19s quiet
			now = now.Add(200 * time.Millisecond)
			re.evalPresenceFSM(1.0, cfg, now)
			if !re.occupied {
				t.Fatalf("dropped occupied prematurely during quiet interval cycle=%d i=%d", cycle, i)
			}
		}
		for i := 0; i < 5; i++ { // 1s micro-motion burst (score 5.0)
			now = now.Add(200 * time.Millisecond)
			re.evalPresenceFSM(5.0, cfg, now)
		}
	}

	// 4. Isolated single-frame micro spikes every 15s must NOT prevent occupied -> empty expiration
	dropped := false
	for i := 0; i < 200; i++ { // 40s with isolated 1-frame spikes at 15s and 30s
		now = now.Add(200 * time.Millisecond)
		sc := 1.0
		if i == 75 || i == 150 {
			sc = 5.0
		}
		if changed, _, toS, _, _ := re.evalPresenceFSM(sc, cfg, now); changed && toS == "empty" {
			dropped = true
			break
		}
	}
	if !dropped {
		t.Fatalf("isolated 1-frame micro spikes kept occupied alive past hold_sec")
	}
}

func TestRadarFSMReentryGrace(t *testing.T) {
	cfg := RadarConfig{IntervalMs: 200, MicroThresh: 3.5, MotionThresh: 12.0, ConfirmSec: 2, HoldSec: 30}
	if got := radarReentryThresh(cfg); got != 7.3 {
		t.Fatalf("expected reentryThresh=7.3, got %.1f", got)
	}

	re := newRadarEngine()
	now := time.Unix(1700000000, 0)

	// Start occupied, then let hold_sec expire -> occupied -> empty sets lastEmptyAt
	re.occupied = true
	re.occUntil = now.Add(30 * time.Second)
	re.occPeak = 20.0
	for i := 0; i < 160; i++ {
		now = now.Add(200 * time.Millisecond)
		re.evalPresenceFSM(1.0, cfg, now)
		if !re.occupied {
			break
		}
	}
	if re.occupied || re.lastEmptyAt.IsZero() {
		t.Fatalf("expected drop to empty with lastEmptyAt set: occ=%v lastEmptyAt=%v", re.occupied, re.lastEmptyAt)
	}

	// 1. Within grace window: low drift (5.5 < 7.3) and isolated 1-frame spikes (9.0) must NOT re-enter
	for i := 0; i < 50; i++ {
		now = now.Add(200 * time.Millisecond)
		sc := 5.5
		if i == 20 {
			sc = 9.0
		}
		re.evalPresenceFSM(sc, cfg, now)
		if re.occupied {
			t.Fatalf("low drift or 1-frame spike falsely re-entered during grace at i=%d", i)
		}
	}

	// 2. Within grace window (at +60s): sustained moderate seated motion (8.5 for 2.2s) MUST re-enter
	now = re.lastEmptyAt.Add(60 * time.Second)
	re.lastEvalAt = now.Add(-200 * time.Millisecond)
	reentered := false
	for i := 0; i < 12; i++ {
		now = now.Add(200 * time.Millisecond)
		if changed, _, toS, _, _ := re.evalPresenceFSM(8.5, cfg, now); changed && toS == "occupied" {
			reentered = true
			break
		}
	}
	if !reentered {
		t.Fatalf("sustained moderate motion (8.5) failed to re-enter within grace window")
	}

	// 3. Drop to empty again, then advance past 5m grace window: sustained 9.5 must NOT wake empty
	for i := 0; i < 200; i++ {
		now = now.Add(200 * time.Millisecond)
		re.evalPresenceFSM(1.0, cfg, now)
		if !re.occupied {
			break
		}
	}
	if re.occupied {
		t.Fatalf("failed to drop to empty second time")
	}
	now = re.lastEmptyAt.Add(radarReentryGrace + 5*time.Second)
	re.lastEvalAt = now.Add(-200 * time.Millisecond)
	for i := 0; i < 30; i++ {
		now = now.Add(200 * time.Millisecond)
		re.evalPresenceFSM(9.5, cfg, now)
		if re.occupied {
			t.Fatalf("moderate motion (9.5) woke empty AFTER grace window expired at i=%d", i)
		}
	}
}

func TestHandleRadarRaw(t *testing.T) {
	srv := &Server{
		radar: newRadarEngine(),
		cfg:   defaultPanelConfig(),
	}

	// Bad method -> 405
	rec405 := httptest.NewRecorder()
	srv.handleRadarRaw(rec405, httptest.NewRequest(http.MethodPost, "/api/radar/raw", nil))
	if rec405.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405, got %d", rec405.Code)
	}

	// Bad sec -> 400
	rec400 := httptest.NewRecorder()
	srv.handleRadarRaw(rec400, httptest.NewRequest(http.MethodGet, "/api/radar/raw?sec=-5", nil))
	if rec400.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", rec400.Code)
	}

	// Live streaming: start handler, inject 2 synthetic CSIMON payloads, cancel context
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodGet, "/api/radar/raw", nil).WithContext(ctx)
	rr := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		srv.handleRadarRaw(rr, req)
		close(done)
	}()

	// Wait for subscriber registration
	for i := 0; i < 50; i++ {
		srv.radar.mu.Lock()
		n := len(srv.radar.rawSubs)
		srv.radar.mu.Unlock()
		if n == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	payload := make([]byte, 0xe0)
	binary.LittleEndian.PutUint16(payload[0x10:0x12], 0x100d)
	r0, r1 := int8(-42), int8(-45)
	payload[0x1c] = byte(r0)
	payload[0x1d] = byte(r1)
	for i := 0; i < 28; i++ {
		off := 0x60 + i*4
		binary.LittleEndian.PutUint16(payload[off:off+2], uint16(int16(100+i)))
		binary.LittleEndian.PutUint16(payload[off+2:off+4], uint16(int16(-50-i)))
	}
	srv.ingestCSIPayload(payload)
	srv.ingestCSIPayload(payload)

	time.Sleep(40 * time.Millisecond)
	cancel()
	<-done

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rr.Code)
	}
	lines := strings.Split(strings.TrimSpace(rr.Body.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 NDJSON lines, got %d: %q", len(lines), rr.Body.String())
	}
	var got radarRawRecord
	if err := json.Unmarshal([]byte(lines[0]), &got); err != nil {
		t.Fatalf("unmarshal failed: %v", err)
	}
	if got.Chanspec != 0x100d || got.RSSI0 != -42 || got.RSSI1 != -45 || got.IQ[0] != 100 || got.IQ[1] != -50 || got.IQ[54] != 127 || got.IQ[55] != -77 {
		t.Fatalf("unexpected raw record: %+v", got)
	}

	srv.radar.mu.Lock()
	rem := len(srv.radar.rawSubs)
	srv.radar.mu.Unlock()
	if rem != 0 {
		t.Fatalf("expected 0 remaining subscribers, got %d", rem)
	}
}

func TestRadarConfigNormalizationAndMultiTarget(t *testing.T) {
	// 1. Legacy single-target config migrates seamlessly with baseline preserved
	base := &RadarBaseline{
		Med:      [6]float64{3.0, 1.4, 2.2, 0.2, 0.1, 0.2},
		IQR:      [6]float64{0.8, 0.4, 0.7, 0.35, 0.35, 0.35},
		Chanspec: "0x100d",
	}
	legacy := normalizeRadarConfig(RadarConfig{
		Enabled:      true,
		Iface:        "wl0",
		TargetMAC:    "aa:bb:cc:11:22:01",
		IntervalMs:   200,
		MicroThresh:  6.2,
		MotionThresh: 15.5,
		ConfirmSec:   2,
		HoldSec:      180,
		Baseline:     base,
	})
	if legacy.FusionMode != radarFusionConsensus {
		t.Fatalf("expected default fusion mode consensus, got %q", legacy.FusionMode)
	}
	if len(legacy.Targets) != 1 || legacy.Targets[0].MAC != "AA:BB:CC:11:22:01" || legacy.Targets[0].Iface != "wl0" {
		t.Fatalf("legacy migration failed: %+v", legacy.Targets)
	}
	if legacy.Targets[0].Baseline == nil || legacy.Targets[0].Baseline.Chanspec != "0x100d" {
		t.Fatalf("legacy baseline lost: %+v", legacy.Targets[0].Baseline)
	}

	// 2. Multi-target deduplication, invalid MAC filtering, all-BSS interface preservation, and cap
	rawTargets := []RadarTarget{
		{MAC: "aa:bb:cc:dd:ee:01", Label: "AC", Iface: "wl0.1"},
		{MAC: "AA:BB:CC:DD:EE:01", Label: "Dup", Iface: "wl0"},
		{MAC: "not-a-mac", Label: "Bad", Iface: "wl1"},
		{MAC: "aa:bb:cc:dd:ee:02", Label: "TV", Iface: "wl1.1"},
		{MAC: "aa:bb:cc:dd:ee:03", Label: "Plug", Iface: ""},
	}
	for i := 4; i <= 12; i++ {
		rawTargets = append(rawTargets, RadarTarget{
			MAC:   "AA:BB:CC:DD:EE:" + string([]byte{'0' + byte(i/10), '0' + byte(i%10)}),
			Iface: "auto",
		})
	}
	multi := normalizeRadarConfig(RadarConfig{
		Enabled:    true,
		FusionMode: "weighted",
		Targets:    rawTargets,
	})
	if multi.FusionMode != radarFusionWeighted {
		t.Fatalf("expected weighted fusion mode, got %q", multi.FusionMode)
	}
	if len(multi.Targets) != radarMaxTargets {
		t.Fatalf("expected cap at %d targets, got %d", radarMaxTargets, len(multi.Targets))
	}
	if multi.Targets[0].Iface != "wl0.1" || multi.Targets[1].Iface != "wl1.1" || multi.Targets[2].Iface != "auto" {
		t.Fatalf("unexpected target ifaces: %+v", multi.Targets[:3])
	}
	if multi.TargetMAC != "AA:BB:CC:DD:EE:01" || multi.Iface != "wl0" {
		t.Fatalf("legacy mirror mismatch: mac=%s iface=%s", multi.TargetMAC, multi.Iface)
	}
}

func TestMatchTargetsOnRadioAllBSS(t *testing.T) {
	cfg := normalizeRadarConfig(RadarConfig{
		Enabled: true,
		Targets: []RadarTarget{
			{MAC: "AA:BB:CC:DD:EE:01", Iface: "auto"},  // follows across wl0/wl0.1/wl1/wl1.1
			{MAC: "AA:BB:CC:DD:EE:02", Iface: "wl0.1"}, // IoT BSS only
			{MAC: "AA:BB:CC:DD:EE:03", Iface: "wl0"},   // any 2.4G BSS (wl0 or wl0.1)
			{MAC: "AA:BB:CC:DD:EE:04", Iface: "wl1.1"}, // 5G guest BSS only
		},
	})
	assocWL0 := map[string]string{
		"AA:BB:CC:DD:EE:01": "wl0.1",
		"AA:BB:CC:DD:EE:02": "wl0.1",
		"AA:BB:CC:DD:EE:03": "wl0.1", // radio-level wl0 filter matches wl0.1 too
		"AA:BB:CC:DD:EE:04": "wl0",   // filtered out because target requires wl1.1
	}
	macs0, bss0 := matchTargetsOnRadio(cfg, "wl0", assocWL0)
	if len(macs0) != 3 || bss0["AA:BB:CC:DD:EE:01"] != "wl0.1" || bss0["AA:BB:CC:DD:EE:02"] != "wl0.1" || bss0["AA:BB:CC:DD:EE:03"] != "wl0.1" {
		t.Fatalf("wl0 match unexpected: macs=%v bss=%v", macs0, bss0)
	}

	assocWL1 := map[string]string{
		"AA:BB:CC:DD:EE:01": "wl1",
		"AA:BB:CC:DD:EE:04": "wl1.1",
	}
	macs1, bss1 := matchTargetsOnRadio(cfg, "wl1", assocWL1)
	if len(macs1) != 2 || bss1["AA:BB:CC:DD:EE:01"] != "wl1" || bss1["AA:BB:CC:DD:EE:04"] != "wl1.1" {
		t.Fatalf("wl1 match unexpected: macs=%v bss=%v", macs1, bss1)
	}
}

func TestFuseRadarScoresAndAntiThroughWall(t *testing.T) {
	// Single target: passthrough
	e, h := fuseRadarScores([]float64{18.5}, radarFusionConsensus, 15.0)
	if e != 18.5 || h != 18.5 {
		t.Fatalf("single target mismatch: entry=%.2f hold=%.2f", e, h)
	}

	// Consensus: neighbor walking through wall spikes ONE link to 20.0 while 2nd link stays quiet (1.5)
	// entry = 0.40*20 + 0.60*1.5 = 8.9 < 15.0 (suppressed!), while hold = 20.0 (seated micro-hold stays alive)
	e, h = fuseRadarScores([]float64{20.0, 1.5}, radarFusionConsensus, 15.0)
	if e != 8.9 || h != 20.0 {
		t.Fatalf("consensus anti-through-wall mismatch: entry=%.2f hold=%.2f", e, h)
	}

	// Consensus: person in room perturbs BOTH links (18.0 and 14.0) -> entry = 15.6 >= 15.0
	e, h = fuseRadarScores([]float64{18.0, 14.0}, radarFusionConsensus, 15.0)
	if e != 15.6 || h != 18.0 {
		t.Fatalf("consensus dual-link trigger mismatch: entry=%.2f hold=%.2f", e, h)
	}

	// Consensus: direct strong in-room motion on 1 link (>= 2*motionThresh = 30.0) fast-tracks
	e, h = fuseRadarScores([]float64{35.0, 2.0}, radarFusionConsensus, 15.0)
	if e != 35.0 || h != 35.0 {
		t.Fatalf("consensus strong single-link mismatch: entry=%.2f hold=%.2f", e, h)
	}

	// Max mode: highest sensitivity
	e, h = fuseRadarScores([]float64{20.0, 1.5}, radarFusionMax, 15.0)
	if e != 20.0 || h != 20.0 {
		t.Fatalf("max mode mismatch: entry=%.2f hold=%.2f", e, h)
	}

	// Weighted mode: 0.65*top1 + 0.35*top2
	e, h = fuseRadarScores([]float64{20.0, 10.0}, radarFusionWeighted, 15.0)
	if e != 16.5 || h != 20.0 {
		t.Fatalf("weighted mode mismatch: entry=%.2f hold=%.2f", e, h)
	}
}

func TestIngestCSIPayloadMultiTargetDemux(t *testing.T) {
	srv := &Server{
		radar: newRadarEngine(),
		cfg:   defaultPanelConfig(),
	}
	srv.cfg.Radar = normalizeRadarConfig(RadarConfig{
		Enabled: true,
		Targets: []RadarTarget{
			{MAC: "AA:BB:CC:11:22:01", Label: "AC", Iface: "wl0.1"},
			{MAC: "11:22:33:44:55:66", Label: "TV", Iface: "wl1"},
		},
	})

	makePkt := func(mac [6]byte, r0, r1 int8, amp int16) []byte {
		p := make([]byte, 0xe0)
		copy(p[0x04:0x0a], mac[:])
		binary.LittleEndian.PutUint16(p[0x10:0x12], 0x100d)
		p[0x1c] = byte(r0)
		p[0x1d] = byte(r1)
		for i := 0; i < 28; i++ {
			off := 0x60 + i*4
			binary.LittleEndian.PutUint16(p[off:off+2], uint16(amp))
			binary.LittleEndian.PutUint16(p[off+2:off+4], uint16(-amp/2))
		}
		return p
	}

	// Direct network byte order MAC at payload[0x04:0x0a]
	srv.ingestCSIPayloadForRadio("wl0", makePkt([6]byte{0xaa, 0xbb, 0xcc, 0x11, 0x22, 0x01}, -40, -43, 120))
	// Halfword-swapped fallback (in case firmware endian-swaps 16-bit words)
	srv.ingestCSIPayloadForRadio("wl1", makePkt([6]byte{0x22, 0x11, 0x44, 0x33, 0x66, 0x55}, -51, -54, 150))
	// Corrupted/unmatched non-zero header MAC must be dropped cleanly
	srv.ingestCSIPayloadForRadio("wl0", makePkt([6]byte{0x0c, 0x10, 0x8d, 0xe5, 0x30, 0x00}, -90, -90, 999))

	srv.radar.mu.Lock()
	defer srv.radar.mu.Unlock()
	t1 := srv.radar.targets["AA:BB:CC:11:22:01"]
	t2 := srv.radar.targets["11:22:33:44:55:66"]
	if t1 == nil || t1.frames != 1 || t1.rssi0 != -40 || t1.radio != "wl0" {
		t.Fatalf("target 1 demux failed: %+v", t1)
	}
	if t2 == nil || t2.frames != 1 || t2.rssi0 != -51 || t2.radio != "wl1" {
		t.Fatalf("target 2 demux failed: %+v", t2)
	}
	if srv.radar.frames != 2 {
		t.Fatalf("expected 2 total frames (corrupted frame dropped), got %d", srv.radar.frames)
	}
}

func TestRadarAwayModeConsensusAndHold(t *testing.T) {
	cfg := RadarConfig{
		IntervalMs:   200,
		FusionMode:   radarFusionConsensus,
		MicroThresh:  4.0,
		MotionThresh: 13.0,
		ConfirmSec:   2,
		HoldSec:      180,
	}
	re := newRadarEngine()
	now := time.Unix(1700000000, 0)

	// 1. While away (homeMask == 0), a 2s single-link spike (38.9 vs 1.5) fused with 4x bypass
	// yields entryScore=16.46 (< 3*MotionThresh), requiring 3.0s -> 2.0s burst must NOT wake empty.
	for i := 0; i < 10; i++ {
		now = now.Add(200 * time.Millisecond)
		entry, hold := fuseRadarScoresWithBypass([]float64{38.9, 1.5}, cfg.FusionMode, cfg.MotionThresh, cfg.MotionThresh*4.0)
		re.evalPresenceFSMDualWithAway(entry, hold, cfg, now, true)
	}
	if re.occupied {
		t.Fatalf("2s single-link spike falsely woke occupied in away mode")
	}

	// 2. Even if occupied is entered while away, single-link micro drift (hold=7.5, entry=3.0)
	// must NOT renew hold and must expire within 45s (capped hold) instead of 180s.
	re.occupied = true
	re.occUntil = now.Add(180 * time.Second)
	re.occPeak = 20.0
	droppedAt := -1
	for i := 0; i < 250; i++ { // 50s
		now = now.Add(200 * time.Millisecond)
		entry, hold := fuseRadarScoresWithBypass([]float64{7.5, 0.0}, cfg.FusionMode, cfg.MotionThresh, cfg.MotionThresh*4.0)
		if changed, _, toS, _, _ := re.evalPresenceFSMDualWithAway(entry, hold, cfg, now, true); changed && toS == "empty" {
			droppedAt = i
			break
		}
	}
	if droppedAt < 0 || droppedAt > 235 {
		t.Fatalf("expected away mode single-link micro drift to expire within 45s, droppedAt=%d (occ=%v)", droppedAt, re.occupied)
	}

	// 3. When home (away == false), single-link holdScore (7.5 >= 4.0) sustains seated occupied past 50s.
	re.occupied = true
	re.occUntil = now.Add(180 * time.Second)
	for i := 0; i < 300; i++ { // 60s
		now = now.Add(200 * time.Millisecond)
		entry, hold := fuseRadarScores([]float64{7.5, 0.0}, cfg.FusionMode, cfg.MotionThresh)
		re.evalPresenceFSMDualWithAway(entry, hold, cfg, now, false)
		if !re.occupied {
			t.Fatalf("home mode dropped seated single-link micro at i=%d", i)
		}
	}
}
