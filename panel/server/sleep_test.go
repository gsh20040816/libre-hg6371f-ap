package main

import (
	"testing"
	"time"
)

func TestAnalyzeSleepNormalNight(t *testing.T) {
	loc := time.FixedZone("CST", 8*3600)
	base := time.Date(2026, 11, 28, 0, 30, 0, 0, loc)
	now := time.Date(2026, 11, 28, 9, 30, 0, 0, loc)
	cfg := RadarConfig{MicroThresh: 3.5, MotionThresh: 12.0}

	var hist []RadarMinute
	// 00:30 - 01:00 (30m): awake pre-sleep activity
	for i := 0; i < 30; i++ {
		hist = append(hist, RadarMinute{
			Ts:        base.Add(time.Duration(i) * time.Minute).Unix(),
			PeakScore: 22.0,
			MeanScore: 8.5,
			MicroSec:  45,
			ActiveSec: 20,
			HomeMask:  homeMaskPresent,
		})
	}
	// 01:00 - 08:30 (450m): sleep with periodic turns & one 4m WASO at 04:00
	for i := 30; i < 480; i++ {
		ts := base.Add(time.Duration(i) * time.Minute).Unix()
		if i >= 210 && i < 214 { // 04:00 - 04:03 WASO
			hist = append(hist, RadarMinute{
				Ts: ts, PeakScore: 28.0, MeanScore: 13.0, MicroSec: 50, ActiveSec: 25, HomeMask: homeMaskPresent,
			})
			continue
		}
		if i%45 == 0 { // brief roll-over every 45m
			hist = append(hist, RadarMinute{
				Ts: ts, PeakScore: 18.0, MeanScore: 2.2, MicroSec: 8, ActiveSec: 3, HomeMask: homeMaskPresent,
			})
			continue
		}
		if i >= 300 && i < 360 { // 05:30 - 06:30 light micro-motion
			hist = append(hist, RadarMinute{
				Ts: ts, PeakScore: 5.5, MeanScore: 2.1, MicroSec: 12, ActiveSec: 0, HomeMask: homeMaskPresent,
			})
			continue
		}
		// Deep still
		hist = append(hist, RadarMinute{
			Ts: ts, PeakScore: 1.4, MeanScore: 0.4, MicroSec: 0, ActiveSec: 0, HomeMask: homeMaskPresent,
		})
	}
	// 08:30 - 09:00 (30m): wake-up activity
	for i := 480; i < 510; i++ {
		hist = append(hist, RadarMinute{
			Ts:        base.Add(time.Duration(i) * time.Minute).Unix(),
			PeakScore: 45.0,
			MeanScore: 15.0,
			MicroSec:  55,
			ActiveSec: 30,
			HomeMask:  homeMaskPresent,
		})
	}

	res := analyzeSleep(hist, cfg, now, loc)
	if !res.Available {
		t.Fatalf("expected sleep available, got reason=%s", res.Reason)
	}
	if res.Onset != "01:00" && res.Onset != "01:01" {
		t.Fatalf("expected onset ~01:00, got %s", res.Onset)
	}
	if res.Wakeup != "08:29" && res.Wakeup != "08:30" {
		t.Fatalf("expected wakeup ~08:30, got %s", res.Wakeup)
	}
	if res.StillSleeping {
		t.Fatalf("expected still_sleeping=false")
	}
	if len(res.WasoBouts) != 1 || res.WasoBouts[0].Min < 3 {
		t.Fatalf("expected 1 WASO bout around 04:00, got %+v", res.WasoBouts)
	}
	if res.DeepMin < 200 || res.LightMin < 50 {
		t.Fatalf("unexpected stage split: deep=%d light=%d waso=%d", res.DeepMin, res.LightMin, res.WasoMin)
	}
	if res.Score < 75 || res.Score > 100 {
		t.Fatalf("unexpected score %d (%+v)", res.Score, res.Breakdown)
	}
}

func TestAnalyzeSleepRejectsEmptyRoom(t *testing.T) {
	loc := time.FixedZone("CST", 8*3600)
	base := time.Date(2026, 11, 28, 0, 0, 0, 0, loc)
	now := time.Date(2026, 11, 28, 9, 0, 0, 0, loc)
	cfg := RadarConfig{MicroThresh: 3.5, MotionThresh: 12.0}

	// Case 1: sta_monitor reports away (HomeMask == 0)
	var awayHist []RadarMinute
	for i := 0; i < 360; i++ {
		awayHist = append(awayHist, RadarMinute{
			Ts: base.Add(time.Duration(i) * time.Minute).Unix(), PeakScore: 1.2, MeanScore: 0.3, HomeMask: 0,
		})
	}
	if res := analyzeSleep(awayHist, cfg, now, loc); res.Available {
		t.Fatalf("away room should not be classified as sleep: %+v", res)
	}

	// Case 2: sta_monitor disabled (fallback) + 6h zero motion anchors -> empty room
	var emptyHist []RadarMinute
	for i := 0; i < 360; i++ {
		emptyHist = append(emptyHist, RadarMinute{
			Ts: base.Add(time.Duration(i) * time.Minute).Unix(), PeakScore: 1.5, MeanScore: 0.4, HomeMask: homeMaskFallback,
		})
	}
	if res := analyzeSleep(emptyHist, cfg, now, loc); res.Available {
		t.Fatalf("flat empty room with 0 anchors should not be classified as sleep: %+v", res)
	}
}

func TestAnalyzeSleepWakeSealIgnoresPostWakeSittingAndShortBathroomTrip(t *testing.T) {
	loc := time.FixedZone("CST", 8*3600)
	base := time.Date(2026, 11, 29, 0, 30, 0, 0, loc)
	now := time.Date(2026, 11, 29, 11, 0, 0, 0, loc)
	cfg := RadarConfig{MicroThresh: 4.0, MotionThresh: 13.0}

	var hist []RadarMinute
	// 00:30 - 01:00 (30m): awake pre-sleep
	for i := 0; i < 30; i++ {
		hist = append(hist, RadarMinute{
			Ts: base.Add(time.Duration(i) * time.Minute).Unix(),
			PeakScore: 25.0, MeanScore: 10.0, MicroSec: 45, ActiveSec: 18, HomeMask: homeMaskPresent,
		})
	}
	// 01:00 - 09:28 (508m): sleep with:
	//   - 04:50 - 05:15 (25m): micro-only posture drift (score ~5.5, zero motion >=13) -> must NOT seal
	//   - 08:10 - 08:14 (5m): bathroom trip back-to-sleep (high motion in single 5m bucket) -> must NOT seal
	for i := 30; i < 538; i++ {
		ts := base.Add(time.Duration(i) * time.Minute).Unix()
		if i >= 260 && i < 285 { // 04:50 - 05:14 micro-only drift
			hist = append(hist, RadarMinute{
				Ts: ts, PeakScore: 6.5, MeanScore: 5.5, MicroSec: 45, ActiveSec: 0, HomeMask: homeMaskPresent,
			})
			continue
		}
		if i >= 460 && i < 465 { // 08:10 - 08:14 5-min bathroom trip
			hist = append(hist, RadarMinute{
				Ts: ts, PeakScore: 55.0, MeanScore: 24.0, MicroSec: 40, ActiveSec: 20, HomeMask: homeMaskPresent,
			})
			continue
		}
		if i%50 == 0 {
			hist = append(hist, RadarMinute{
				Ts: ts, PeakScore: 18.0, MeanScore: 2.0, MicroSec: 8, ActiveSec: 2, HomeMask: homeMaskPresent,
			})
			continue
		}
		hist = append(hist, RadarMinute{
			Ts: ts, PeakScore: 1.5, MeanScore: 0.6, MicroSec: 0, ActiveSec: 0, HomeMask: homeMaskPresent,
		})
	}
	// 09:28 - 09:46 (18m): genuine wake-up across >=2 5-min buckets
	for i := 538; i < 556; i++ {
		hist = append(hist, RadarMinute{
			Ts: base.Add(time.Duration(i) * time.Minute).Unix(),
			PeakScore: 48.0, MeanScore: 12.5, MicroSec: 45, ActiveSec: 12, HomeMask: homeMaskPresent,
		})
	}
	// 09:46 - 10:55 (69m): quiet desk sitting / empty room after waking up -> must NOT drag wakeup past 09:28
	for i := 556; i < 625; i++ {
		hist = append(hist, RadarMinute{
			Ts: base.Add(time.Duration(i) * time.Minute).Unix(),
			PeakScore: 1.8, MeanScore: 0.7, MicroSec: 0, ActiveSec: 0, HomeMask: homeMaskPresent,
		})
	}

	res := analyzeSleep(hist, cfg, now, loc)
	if !res.Available {
		t.Fatalf("expected sleep available, got reason=%s", res.Reason)
	}
	if res.Onset != "01:00" && res.Onset != "01:01" {
		t.Fatalf("expected onset ~01:00, got %s", res.Onset)
	}
	if res.Wakeup < "09:25" || res.Wakeup > "09:30" {
		t.Fatalf("expected sealed wakeup ~09:28 (not dragged to 10:55), got %s", res.Wakeup)
	}
	if res.StillSleeping {
		t.Fatalf("expected still_sleeping=false once sealed")
	}

	// Verify adaptive scaling: 2x calibrated thresholds + 2x scores must produce the exact same sealed wakeup.
	cfg2x := RadarConfig{MicroThresh: 8.0, MotionThresh: 26.0}
	hist2x := make([]RadarMinute, len(hist))
	for i, m := range hist {
		m.PeakScore *= 2
		m.MeanScore *= 2
		hist2x[i] = m
	}
	res2x := analyzeSleep(hist2x, cfg2x, now, loc)
	if !res2x.Available || res2x.Wakeup != res.Wakeup || res2x.StillSleeping {
		t.Fatalf("adaptive 2x scaling mismatch: got wakeup=%s still=%v, want %s", res2x.Wakeup, res2x.StillSleeping, res.Wakeup)
	}
}

func TestAnalyzeSleepRejectsEveningDeskSitting(t *testing.T) {
	loc := time.FixedZone("CST", 8*3600)
	base := time.Date(2026, 11, 29, 21, 0, 0, 0, loc)
	cfg := RadarConfig{MicroThresh: 4.0, MotionThresh: 13.0}

	// 21:00 - 22:09 (70m): evening desk sitting / phone scrolling
	// Low active_sec (0-4s) so e5 stays ~0.18-0.26 (< 0.28), but continuous micro-motion (10-24s)
	// and periodic postural shifts (peak >= 13 every ~2-3 min).
	var hist []RadarMinute
	for i := 0; i < 70; i++ {
		ts := base.Add(time.Duration(i) * time.Minute).Unix()
		act := 0
		pk := 10.5
		mean := 2.8
		mic := 14
		if i%3 == 1 {
			act = 3
			pk = 32.0
			mean = 4.5
			mic = 20
		} else if i%7 == 0 {
			act = 1
			pk = 14.5
			mean = 3.2
			mic = 11
		}
		hist = append(hist, RadarMinute{
			Ts:        ts,
			PeakScore: pk,
			MeanScore: mean,
			MicroSec:  mic,
			ActiveSec: act,
			OccSec:    60,
			HomeMask:  homeMaskPresent,
		})
	}

	nowSitting := time.Date(2026, 11, 29, 22, 10, 0, 0, loc)
	res := analyzeSleep(hist, cfg, nowSitting, loc)
	if res.Available {
		t.Fatalf("evening desk-sitting should not be classified as sleep, got onset=%s tst=%dm deep=%dm turns=%.1f/h",
			res.Onset, res.TSTMin, res.DeepMin, res.TurnsPerHr)
	}

	// 22:10 - 23:09 (60m): genuine bedtime stillness -> should detect onset ~22:10 with deep sleep
	for i := 70; i < 130; i++ {
		ts := base.Add(time.Duration(i) * time.Minute).Unix()
		if i == 105 { // single brief turn at 22:45
			hist = append(hist, RadarMinute{
				Ts: ts, PeakScore: 22.0, MeanScore: 2.5, MicroSec: 6, ActiveSec: 2, OccSec: 60, HomeMask: homeMaskPresent,
			})
			continue
		}
		hist = append(hist, RadarMinute{
			Ts: ts, PeakScore: 1.6, MeanScore: 0.9, MicroSec: 0, ActiveSec: 0, OccSec: 0, HomeMask: homeMaskPresent,
		})
	}

	nowSleeping := time.Date(2026, 11, 29, 23, 10, 0, 0, loc)
	res2 := analyzeSleep(hist, cfg, nowSleeping, loc)
	if !res2.Available || !res2.StillSleeping {
		t.Fatalf("expected genuine sleep after 22:10, got available=%v still=%v reason=%s",
			res2.Available, res2.StillSleeping, res2.Reason)
	}
	if res2.Onset < "22:09" || res2.Onset > "22:12" {
		t.Fatalf("expected onset ~22:10 (not dragged into desk-sitting), got %s", res2.Onset)
	}
	if res2.DeepMin < 10 {
		t.Fatalf("expected deep sleep >= 10m, got %d", res2.DeepMin)
	}
}

func TestAnalyzeSleepIgnoresMorningMicroPlateauAndDetectsGentleWakeup(t *testing.T) {
	loc := time.FixedZone("CST", 8*3600)
	base := time.Date(2026, 12, 2, 1, 30, 0, 0, loc)
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, loc)
	cfg := RadarConfig{MicroThresh: 4.0, MotionThresh: 13.0}

	var hist []RadarMinute
	// 01:30 - 02:04 (35m): awake in bed
	for i := 0; i < 35; i++ {
		hist = append(hist, RadarMinute{
			Ts:        base.Add(time.Duration(i) * time.Minute).Unix(),
			PeakScore: 35.0, MeanScore: 10.0, MicroSec: 30, ActiveSec: 16, HomeMask: homeMaskPresent,
		})
	}
	// 02:05 - 09:44 (460m): sleeping, with 06:15-06:34 micro plateau + brief turn (act=11s total)
	for i := 35; i < 495; i++ {
		ts := base.Add(time.Duration(i) * time.Minute).Unix()
		minOfDay := 90 + i // minutes since 00:00
		switch {
		case minOfDay >= 375 && minOfDay <= 377: // 06:15 - 06:17
			hist = append(hist, RadarMinute{Ts: ts, PeakScore: 8.1, MeanScore: 5.6, MicroSec: 59, ActiveSec: 0, HomeMask: homeMaskPresent})
		case minOfDay >= 378 && minOfDay <= 380: // 06:18 - 06:20 brief turns
			hist = append(hist, RadarMinute{Ts: ts, PeakScore: 29.0, MeanScore: 9.2, MicroSec: 60, ActiveSec: 3, HomeMask: homeMaskPresent})
		case minOfDay >= 381 && minOfDay <= 389: // 06:21 - 06:29 act=0 micro drift
			hist = append(hist, RadarMinute{Ts: ts, PeakScore: 10.5, MeanScore: 7.9, MicroSec: 60, ActiveSec: 0, HomeMask: homeMaskPresent})
		case minOfDay == 390: // 06:30 marginal 1s peak 13.01
			hist = append(hist, RadarMinute{Ts: ts, PeakScore: 13.01, MeanScore: 9.1, MicroSec: 60, ActiveSec: 1, HomeMask: homeMaskPresent})
		case i%45 == 0:
			hist = append(hist, RadarMinute{Ts: ts, PeakScore: 26.0, MeanScore: 3.0, MicroSec: 10, ActiveSec: 4, HomeMask: homeMaskPresent})
		default:
			hist = append(hist, RadarMinute{Ts: ts, PeakScore: 1.8, MeanScore: 0.6, MicroSec: 0, ActiveSec: 0, HomeMask: homeMaskPresent})
		}
	}
	// 09:45 - 09:53 (9m): gentle real wakeup (isAwake at 09:45, then intermittent rising motion)
	gentleWake := []struct {
		pk, mean float64
		mic, act int
	}{
		{52.76, 10.44, 34, 16},
		{35.10, 5.98, 22, 9},
		{30.39, 4.44, 19, 3},
		{32.23, 4.24, 13, 6},
		{13.76, 2.10, 6, 1},
		{42.77, 5.03, 16, 6},
		{3.38, 1.43, 0, 0},
		{37.04, 4.48, 12, 5},
		{37.54, 5.42, 14, 6},
	}
	for k, w := range gentleWake {
		hist = append(hist, RadarMinute{
			Ts:        base.Add(time.Duration(495+k) * time.Minute).Unix(),
			PeakScore: w.pk, MeanScore: w.mean, MicroSec: w.mic, ActiveSec: w.act, HomeMask: homeMaskPresent,
		})
	}
	// 09:54 - 10:01 (8m): quiet post-wake phone/sitting before brisk walking
	for k := 0; k < 8; k++ {
		hist = append(hist, RadarMinute{
			Ts:        base.Add(time.Duration(504+k) * time.Minute).Unix(),
			PeakScore: 6.0, MeanScore: 1.6, MicroSec: 4, ActiveSec: 0, HomeMask: homeMaskPresent,
		})
	}
	// 10:02 - 10:11 (10m): getting ready & leaving
	for k := 0; k < 10; k++ {
		hist = append(hist, RadarMinute{
			Ts:        base.Add(time.Duration(512+k) * time.Minute).Unix(),
			PeakScore: 120.0, MeanScore: 30.0, MicroSec: 40, ActiveSec: 25, HomeMask: homeMaskPresent,
		})
	}
	// 10:12 - 10:40: away
	for k := 0; k < 29; k++ {
		hist = append(hist, RadarMinute{
			Ts:        base.Add(time.Duration(522+k) * time.Minute).Unix(),
			PeakScore: 2.0, MeanScore: 0.8, MicroSec: 0, ActiveSec: 0, HomeMask: 0,
		})
	}

	res := analyzeSleep(hist, cfg, now, loc)
	if !res.Available {
		t.Fatalf("expected sleep available, got reason=%s", res.Reason)
	}
	if res.Onset < "02:04" || res.Onset > "02:06" {
		t.Fatalf("expected onset ~02:05, got %s", res.Onset)
	}
	if res.Wakeup < "09:43" || res.Wakeup > "09:46" {
		t.Fatalf("expected wakeup ~09:45 (not 06:14 or 10:02), got %s", res.Wakeup)
	}
}

func TestAnalyzeSleepSkipsPreBedShowerAndEmptyRoom(t *testing.T) {
	loc := time.FixedZone("CST", 8*3600)
	base := time.Date(2026, 12, 2, 23, 30, 0, 0, loc)
	now := time.Date(2026, 12, 3, 11, 55, 0, 0, loc)
	cfg := RadarConfig{MicroThresh: 4.0, MotionThresh: 13.0}

	var hist []RadarMinute
	// 23:30 - 23:48 (19m): active pre-shower in bedroom
	for i := 0; i < 19; i++ {
		hist = append(hist, RadarMinute{
			Ts:        base.Add(time.Duration(i) * time.Minute).Unix(),
			PeakScore: 60.0, MeanScore: 18.0, MicroSec: 50, ActiveSec: 30, OccSec: 60, HomeMask: homeMaskPresent,
		})
	}
	// 23:49 - 00:10 (22m): taking a shower outside bedroom (phone left on Wi-Fi: homeMaskPresent, OccSec decays to 0)
	for i := 19; i < 41; i++ {
		occ := 0
		if i < 27 {
			occ = 60
		}
		hist = append(hist, RadarMinute{
			Ts:        base.Add(time.Duration(i) * time.Minute).Unix(),
			PeakScore: 3.0, MeanScore: 1.2, MicroSec: 0, ActiveSec: 0, OccSec: occ, HomeMask: homeMaskPresent,
		})
	}
	// 00:11 - 00:23 (13m): return from shower & getting ready for bed
	for i := 41; i < 54; i++ {
		hist = append(hist, RadarMinute{
			Ts:        base.Add(time.Duration(i) * time.Minute).Unix(),
			PeakScore: 95.0, MeanScore: 22.0, MicroSec: 45, ActiveSec: 25, OccSec: 60, HomeMask: homeMaskPresent,
		})
	}
	// 00:24 - 01:23 (60m): in bed scrolling phone before falling asleep
	for i := 54; i < 114; i++ {
		act, mic, pk, mean := 1, 10, 12.0, 2.5
		if i%4 == 0 {
			act, mic, pk, mean = 7, 22, 32.0, 4.8
		}
		if i == 106 { // 01:16 roll-over
			act, mic, pk, mean = 15, 36, 34.3, 8.7
		}
		hist = append(hist, RadarMinute{
			Ts:        base.Add(time.Duration(i) * time.Minute).Unix(),
			PeakScore: pk, MeanScore: mean, MicroSec: mic, ActiveSec: act, OccSec: 60, HomeMask: homeMaskPresent,
		})
	}
	// 01:24 - 08:29 (426m): sleep with 05:30-05:58 act=0 micro plateau & periodic turns
	for i := 114; i < 540; i++ {
		ts := base.Add(time.Duration(i) * time.Minute).Unix()
		switch {
		case i >= 360 && i <= 388: // 05:30 - 05:58 micro plateau
			hist = append(hist, RadarMinute{Ts: ts, PeakScore: 6.2, MeanScore: 4.3, MicroSec: 38, ActiveSec: 0, OccSec: 60, HomeMask: homeMaskPresent})
		case i%50 == 0:
			hist = append(hist, RadarMinute{Ts: ts, PeakScore: 28.0, MeanScore: 3.5, MicroSec: 12, ActiveSec: 4, OccSec: 60, HomeMask: homeMaskPresent})
		default:
			hist = append(hist, RadarMinute{Ts: ts, PeakScore: 1.5, MeanScore: 0.6, MicroSec: 0, ActiveSec: 0, OccSec: 0, HomeMask: homeMaskPresent})
		}
	}
	// 08:30 (alarm): brief turn, then snoozing 08:31 - 08:48
	hist = append(hist, RadarMinute{Ts: base.Add(540 * time.Minute).Unix(), PeakScore: 29.8, MeanScore: 8.3, MicroSec: 30, ActiveSec: 14, OccSec: 60, HomeMask: homeMaskPresent})
	for i := 541; i < 559; i++ {
		act, mic, pk, mean := 0, 0, 2.5, 1.0
		if i == 550 {
			act, mic, pk, mean = 6, 13, 39.2, 4.1
		}
		hist = append(hist, RadarMinute{Ts: base.Add(time.Duration(i) * time.Minute).Unix(), PeakScore: pk, MeanScore: mean, MicroSec: mic, ActiveSec: act, OccSec: 60, HomeMask: homeMaskPresent})
	}
	// 08:49 - 08:56: waking up, 08:57 - 09:02: getting up & leaving
	for i := 559; i < 567; i++ {
		act, mic, pk, mean := 3, 12, 28.0, 2.8
		if i == 559 {
			act, mic, pk, mean = 4, 17, 34.3, 3.8
		}
		hist = append(hist, RadarMinute{Ts: base.Add(time.Duration(i) * time.Minute).Unix(), PeakScore: pk, MeanScore: mean, MicroSec: mic, ActiveSec: act, OccSec: 60, HomeMask: homeMaskPresent})
	}
	for i := 567; i < 573; i++ {
		hist = append(hist, RadarMinute{Ts: base.Add(time.Duration(i) * time.Minute).Unix(), PeakScore: 90.0, MeanScore: 25.0, MicroSec: 45, ActiveSec: 25, OccSec: 60, HomeMask: homeMaskPresent})
	}
	// 09:03 - 09:30: away
	for i := 573; i < 600; i++ {
		mask := homeMaskPresent
		if i >= 584 {
			mask = 0
		}
		hist = append(hist, RadarMinute{Ts: base.Add(time.Duration(i) * time.Minute).Unix(), PeakScore: 1.6, MeanScore: 0.6, MicroSec: 0, ActiveSec: 0, OccSec: 0, HomeMask: mask})
	}

	res := analyzeSleep(hist, cfg, now, loc)
	if !res.Available {
		t.Fatalf("expected sleep available, got reason=%s", res.Reason)
	}
	if res.Onset < "01:23" || res.Onset > "01:25" {
		t.Fatalf("expected onset ~01:24 (skipping 23:50 shower gap), got %s", res.Onset)
	}
	if res.Wakeup < "08:48" || res.Wakeup > "08:50" {
		t.Fatalf("expected wakeup ~08:49, got %s", res.Wakeup)
	}
	if res.StillSleeping {
		t.Fatalf("expected still_sleeping=false")
	}
}
