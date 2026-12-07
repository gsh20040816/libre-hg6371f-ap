package main

import (
	"fmt"
	"math"
	"net/http"
	"sort"
	"time"
)

const (
	homeMaskPresent  uint8 = 1 << 0 // sta_monitor confirms at least one tracked device is home
	homeMaskFallback uint8 = 1 << 1 // sta_monitor disabled or no targets configured (CSI-only fallback)
)

type SleepStageSeg struct {
	Stage   string `json:"stage"` // "awake" | "deep" | "light" | "waso" | "away"
	StartTs int64  `json:"start_ts"`
	EndTs   int64  `json:"end_ts"`
	Min     int    `json:"min"`
}

type SleepWasoBout struct {
	Start string `json:"start"`
	End   string `json:"end"`
	Min   int    `json:"min"`
}

type SleepBreakdown struct {
	Duration       float64 `json:"duration"`
	ContinuityDeep float64 `json:"continuity_deep"`
	Restlessness   float64 `json:"restlessness"`
	Regularity     float64 `json:"regularity"`
}

type SleepSummary struct {
	Available     bool            `json:"available"`
	Reason        string          `json:"reason,omitempty"`
	Date          string          `json:"date"`
	WindowStart   string          `json:"window_start"`
	WindowEnd     string          `json:"window_end"`
	SampleMins    int             `json:"sample_mins"`
	Onset         string          `json:"onset,omitempty"`
	Wakeup        string          `json:"wakeup,omitempty"`
	OnsetTs       int64           `json:"onset_ts,omitempty"`
	WakeupTs      int64           `json:"wakeup_ts,omitempty"`
	StillSleeping bool            `json:"still_sleeping"`
	TIBMin        int             `json:"tib_min"`
	TSTMin        int             `json:"tst_min"`
	TSTHours      float64         `json:"tst_hours"`
	DeepMin       int             `json:"deep_min"`
	LightMin      int             `json:"light_min"`
	WasoMin       int             `json:"waso_min"`
	EfficiencyPct float64         `json:"efficiency_pct"`
	DeepPct       float64         `json:"deep_pct"`
	Turns         int             `json:"turns"`
	TurnsPerHr    float64         `json:"turns_per_hr"`
	WasoBouts     []SleepWasoBout `json:"waso_bouts,omitempty"`
	Score         int             `json:"score"`
	Breakdown     SleepBreakdown  `json:"breakdown"`
	Stages        []SleepStageSeg `json:"stages,omitempty"`
}

// sleepLocation returns local timezone if non-UTC, otherwise defaults to Asia/Shanghai (UTC+8)
// because Alpine rootfs runs with UTC system clock by default.
func sleepLocation() *time.Location {
	_, off := time.Now().Zone()
	if off != 0 {
		return time.Local
	}
	return time.FixedZone("CST", 8*3600)
}

func sleepNightWindow(now time.Time, loc *time.Location) (winStart, winEnd time.Time, dateStr string) {
	lt := now.In(loc)
	y, m, d := lt.Date()
	if lt.Hour() >= 21 {
		winStart = time.Date(y, m, d, 21, 0, 0, 0, loc)
		winEnd = winStart.Add(15 * time.Hour) // next day 12:00
		dateStr = winEnd.Format("2006-01-02")
		return
	}
	todayNoon := time.Date(y, m, d, 12, 0, 0, 0, loc)
	winStart = todayNoon.Add(-15 * time.Hour) // yesterday 21:00
	winEnd = todayNoon
	dateStr = todayNoon.Format("2006-01-02")
	return
}

// currentHomeMask snapshots sta_monitor presence without holding radar lock.
func (s *Server) currentHomeMask() uint8 {
	if s.stamon == nil {
		return homeMaskFallback
	}
	scfg := s.getConfig().StaMon
	if !scfg.Enabled || len(scfg.Targets) == 0 {
		return homeMaskFallback
	}
	s.stamon.mu.Lock()
	defer s.stamon.mu.Unlock()
	for _, t := range scfg.Targets {
		if st := s.stamon.states[t.MAC]; st != nil && st.Present {
			return homeMaskPresent
		}
	}
	return 0
}

// isOnsetCandidate checks whether [i, i+15) is a genuinely still sleep-onset window
// (guards against evening desk-sitting / phone-scrolling where e5 hovers ~0.20-0.27
// with continuous micro-motion and frequent small postural shifts).
func isOnsetCandidate(i int, sleepOK, isTurn []bool, e5, meanScores []float64, microSecs []int, stillMeanThresh float64) bool {
	if !sleepOK[i] || microSecs[i] > 5 || meanScores[i] >= stillMeanThresh || isTurn[i] {
		return false
	}
	cnt, micSum, turnCnt, stillCnt := 0, 0, 0, 0
	e5Sum := 0.0
	for k := i; k < i+15; k++ {
		if sleepOK[k] {
			cnt++
		}
		e5Sum += e5[k]
		micSum += microSecs[k]
		if isTurn[k] {
			turnCnt++
		}
		if microSecs[k] <= 3 && meanScores[k] < stillMeanThresh && !isTurn[k] {
			stillCnt++
		}
	}
	return cnt >= 13 && (e5Sum/15.0) < 0.12 && (float64(micSum)/15.0) <= 5.0 && turnCnt <= 2 && stillCnt >= 6
}

// findPreSleepBreakout detects when a candidate onset is actually a pre-bed gap
// (e.g. taking a shower with phone left on Wi-Fi, or sitting in another room)
// followed by a sustained awake/active return-to-bed bout, returning the index after
// the breakout so onset search can resume. Returns -1 if no false-start breakout occurs.
func findPreSleepBreakout(onset int, mins []RadarMinute, isAwake, isTurn, isAway []bool, loc *time.Location) int {
	n := len(mins)
	limit := onset + 180
	if limit > n-15 {
		limit = n - 15
	}
	for j := onset + 1; j <= limit; j++ {
		awakeMins, awayMins, activeSum := 0, 0, 0
		var bucketMotion [3]bool
		for k := 0; k < 15; k++ {
			idx := j + k
			if isAway[idx] {
				awayMins++
			}
			if isAwake[idx] {
				awakeMins++
			}
			if isTurn[idx] || isAwake[idx] {
				bucketMotion[k/5] = true
			}
			activeSum += mins[idx].ActiveSec
		}
		motionBuckets := 0
		for _, hit := range bucketMotion {
			if hit {
				motionBuckets++
			}
		}
		sustainedBreakout := awayMins >= 5 || (awakeMins >= 3 && motionBuckets >= 2 && activeSum >= 60)
		if !sustainedBreakout {
			continue
		}

		// Trigger on short (<90m) pre-bed gaps (e.g. shower / stepping out), or longer
		// completely empty-room gaps before late-night bedtime (<03:00) with zero motion anchors.
		isFalseStart := (j - onset) < 90
		if !isFalseStart {
			lt := time.Unix(mins[j].Ts, 0).In(loc)
			if lt.Hour() >= 21 || lt.Hour() < 3 {
				anchors, occZero := 0, 0
				for k := onset; k < j; k++ {
					if isTurn[k] || isAwake[k] {
						anchors++
					}
					if mins[k].OccSec == 0 {
						occZero++
					}
				}
				if anchors == 0 && occZero*4 >= (j-onset)*3 {
					isFalseStart = true
				}
			}
		}
		if !isFalseStart {
			continue
		}

		resume := j + 1
		for k := 0; k < 15; k++ {
			idx := j + k
			if isAwake[idx] || isTurn[idx] || isAway[idx] {
				resume = idx + 1
			}
		}
		return resume
	}
	return -1
}

// findSleepOnset locates the true sleep onset index, skipping premature quiet gaps
// (such as showering before bed) that are followed by sustained awake activity and a later onset.
func findSleepOnset(mins []RadarMinute, sleepOK, isAwake, isTurn, isAway []bool, e5, meanScores []float64, microSecs []int, tMicro float64, loc *time.Location) int {
	n := len(mins)
	stillMeanThresh := 0.60 * tMicro
	for i := 0; i <= n-15; i++ {
		if !isOnsetCandidate(i, sleepOK, isTurn, e5, meanScores, microSecs, stillMeanThresh) {
			continue
		}
		resume := findPreSleepBreakout(i, mins, isAwake, isTurn, isAway, loc)
		if resume > i {
			hasLater := false
			for k := resume; k <= n-15; k++ {
				if isOnsetCandidate(k, sleepOK, isTurn, e5, meanScores, microSecs, stillMeanThresh) {
					hasLater = true
					break
				}
			}
			if hasLater {
				i = resume - 1
				continue
			}
		}
		return i
	}
	return -1
}

// hasReturnToSleepAfter checks whether [start, end) contains a >=60m genuine sleep stretch
// accompanied by at least one human turn/wake anchor, preventing early-morning brief stirring
// from sealing the night prematurely.
func hasReturnToSleepAfter(sleepOK []bool, e5 []float64, isTurn, isAwake []bool, start, end int) bool {
	if end-start < 60 {
		return false
	}
	hasAnchor := false
	for k := start; k < end; k++ {
		if isTurn[k] || isAwake[k] {
			hasAnchor = true
			break
		}
	}
	if !hasAnchor {
		return false
	}
	for s := start; s+60 <= end; s++ {
		okCnt := 0
		eSum := 0.0
		for k := s; k < s+60; k++ {
			if sleepOK[k] {
				okCnt++
			}
			eSum += e5[k]
		}
		if okCnt >= 50 && (eSum/60.0) < 0.12 {
			return true
		}
	}
	return false
}

// analyzeSleep implements deterministic Route A actigraphy sleep analysis (zero LLM / ML).
func analyzeSleep(hist []RadarMinute, cfg RadarConfig, now time.Time, loc *time.Location) SleepSummary {
	if loc == nil {
		loc = sleepLocation()
	}
	winStart, winEnd, dateStr := sleepNightWindow(now, loc)
	out := SleepSummary{
		Date:        dateStr,
		WindowStart: winStart.Format("01-02 15:04"),
		WindowEnd:   winEnd.Format("01-02 15:04"),
	}

	tMicro := cfg.MicroThresh
	if tMicro <= 0 {
		tMicro = 3.5
	}
	tMotion := cfg.MotionThresh
	if tMotion <= tMicro {
		tMotion = 12.0
	}

	wsTs, weTs := winStart.Unix(), winEnd.Unix()
	mins := make([]RadarMinute, 0, len(hist))
	for _, m := range hist {
		if m.Ts >= wsTs && m.Ts <= weTs {
			mins = append(mins, m)
		}
	}
	sort.Slice(mins, func(i, j int) bool { return mins[i].Ts < mins[j].Ts })
	// Deduplicate by timestamp (keep latest)
	if len(mins) > 1 {
		dedup := mins[:0]
		for _, m := range mins {
			if len(dedup) > 0 && dedup[len(dedup)-1].Ts == m.Ts {
				dedup[len(dedup)-1] = m
			} else {
				dedup = append(dedup, m)
			}
		}
		mins = dedup
	}

	out.SampleMins = len(mins)
	if len(mins) < 30 {
		out.Reason = fmt.Sprintf("夜间样本不足（当前 %d 分钟，至少需 30 分钟）", len(mins))
		return out
	}

	n := len(mins)
	energy := make([]float64, n)
	meanScores := make([]float64, n)
	microSecs := make([]int, n)
	isAwake := make([]bool, n)
	isTurn := make([]bool, n)
	isAway := make([]bool, n)
	anyHomeTrack := false
	motionAnchorCount := 0

	for i, m := range mins {
		mean := m.MeanScore
		microSec := m.MicroSec
		activeSec := m.ActiveSec
		mask := m.HomeMask

		// Backwards-compatible fallback for minutes recorded before MeanScore/MicroSec/ActiveSec existed
		if mean == 0 && microSec == 0 && activeSec == 0 && mask == 0 && m.PeakScore > 0 {
			mean = m.PeakScore * 0.45
			if m.PeakScore >= tMicro {
				microSec = 15
			}
			if m.PeakScore >= tMotion {
				activeSec = 8
			}
			mask = homeMaskFallback
		}

		if mask&homeMaskFallback == 0 {
			anyHomeTrack = true
			if mask&homeMaskPresent == 0 {
				isAway[i] = true
			}
		}

		e := math.Min(1.0, float64(activeSec)/15.0)*0.65 + math.Min(1.0, float64(microSec)/35.0)*0.35
		energy[i] = e
		meanScores[i] = mean
		microSecs[i] = microSec
		isAwake[i] = activeSec >= 15 || (microSec >= 40 && activeSec >= 5) || mean >= tMotion
		isTurn[i] = m.PeakScore >= tMotion && activeSec >= 1
		if isTurn[i] || isAwake[i] {
			motionAnchorCount++
		}
	}

	// Empty-room guard when sta_monitor is not tracking: >= 180 min with zero human motion anchors
	if !anyHomeTrack && n >= 180 && motionAnchorCount == 0 {
		out.Reason = "整夜无任何人体活动锚点，判定为空房静置"
		return out
	}

	// 5-minute centered moving average of energy
	e5 := make([]float64, n)
	for i := 0; i < n; i++ {
		lo := i - 2
		if lo < 0 {
			lo = 0
		}
		hi := i + 3
		if hi > n {
			hi = n
		}
		sum := 0.0
		for k := lo; k < hi; k++ {
			sum += energy[k]
		}
		e5[i] = sum / float64(hi-lo)
	}

	sleepOK := make([]bool, n)
	for i := 0; i < n; i++ {
		sleepOK[i] = !isAway[i] && !isAwake[i] && e5[i] < 0.28
	}

	// 1. Sleep onset: first genuine still stretch, rejecting premature quiet gaps (such as
	// taking a shower with phone left in room) followed by sustained awake activity.
	onset := findSleepOnset(mins, sleepOK, isAwake, isTurn, isAway, e5, meanScores, microSecs, tMicro, loc)
	if onset < 0 {
		out.Reason = "未检测到连续 ≥15 分钟的安稳入睡段"
		return out
	}

	// 2. Forward morning wake-up seal: once sustained wake-up activity (or leaving home) occurs
	// after >=3h of sleep and >=05:30 local time, seal the sleep session so subsequent daytime
	// quiet desk-sitting or empty-room periods never drag wakeup forward.
	// All thresholds are derived adaptively from calibrated tMicro / tMotion.
	wakeMeanThresh := math.Max(1.8*tMicro, 0.6*tMotion)
	gentleWakeMeanThresh := 0.85 * tMicro
	sealed := false
	sealEnd := n
	for i := onset + 180; i+15 <= n; i++ {
		lt := time.Unix(mins[i].Ts, 0).In(loc)
		if lt.Hour() < 5 || (lt.Hour() == 5 && lt.Minute() < 30) {
			continue
		}
		if sleepOK[i] && !isTurn[i] && !isAwake[i] && !isAway[i] {
			continue
		}
		microMins := 0
		motionMins := 0
		awakeMins := 0
		awayMins := 0
		activeSum := 0
		meanSum := 0.0
		var bucketMotion [3]bool
		for k := 0; k < 15; k++ {
			idx := i + k
			if isAway[idx] {
				awayMins++
			}
			if microSecs[idx] >= 15 || meanScores[idx] >= tMicro || isAwake[idx] {
				microMins++
			}
			if isAwake[idx] {
				awakeMins++
			}
			if isTurn[idx] || isAwake[idx] {
				motionMins++
				bucketMotion[k/5] = true
			}
			activeSum += mins[idx].ActiveSec
			meanSum += meanScores[idx]
		}
		motionBuckets := 0
		for _, hit := range bucketMotion {
			if hit {
				motionBuckets++
			}
		}
		winMean := meanSum / 15.0
		// Guard against false early seals from act=0 micro-motion plateaus + 1s turns:
		// require genuine gross body movement (activeSum >= 45s or >= 2 awake minutes),
		// while also catching gentler real wake-ups that have sustained turns + awake anchor.
		strongWake := microMins >= 8 && motionMins >= 4 && motionBuckets >= 2 && winMean >= wakeMeanThresh && (activeSum >= 45 || awakeMins >= 2)
		activeWake := motionMins >= 6 && motionBuckets >= 2 && activeSum >= 45 && awakeMins >= 1 && winMean >= gentleWakeMeanThresh
		sustainedWake := strongWake || activeWake
		leftHomeWake := awayMins >= 10
		if !sustainedWake && !leftHomeWake {
			continue
		}
		// Early-morning (<08:30) brief wake guard: if followed by >=90m remaining containing
		// a >=60m genuine back-to-sleep block with human turn anchors, do not seal early.
		if sustainedWake && !leftHomeWake && (lt.Hour() < 8 || (lt.Hour() == 8 && lt.Minute() < 30)) && n-(i+15) >= 90 {
			if hasReturnToSleepAfter(sleepOK, e5, isTurn, isAwake, i+15, n) {
				continue
			}
		}
		sealed = true
		sealEnd = i
		for k := 0; k < 15; k++ {
			idx := i + k
			if !sleepOK[idx] || isTurn[idx] || isAwake[idx] || isAway[idx] {
				sealEnd = idx
				break
			}
		}
		break
	}

	// 2b. Wake-up boundary: last minute (within [onset, sealEnd)) ending a 15-min stretch with >= 12 sleepOK minutes
	searchEnd := n
	if sealed && sealEnd >= onset+15 {
		searchEnd = sealEnd
	}
	wakeup := searchEnd
	for j := searchEnd - 1; j >= onset+15; j-- {
		if !sleepOK[j] {
			continue
		}
		lo := j - 14
		if lo < onset {
			lo = onset
		}
		cnt := 0
		for k := lo; k <= j; k++ {
			if sleepOK[k] {
				cnt++
			}
		}
		if cnt >= 12 {
			wakeup = j + 1
			break
		}
	}
	if wakeup-onset < 30 {
		out.Reason = "有效睡眠段不足 30 分钟"
		return out
	}

	// If sta_monitor was disabled, verify the [onset, wakeup) interval isn't a dead-flat empty room
	if !anyHomeTrack && (wakeup-onset) >= 180 {
		maxQuietRun := 0
		curQuiet := 0
		for i := onset; i < wakeup; i++ {
			if isTurn[i] || isAwake[i] {
				curQuiet = 0
			} else {
				curQuiet++
				if curQuiet > maxQuietRun {
					maxQuietRun = curQuiet
				}
			}
		}
		if maxQuietRun >= 240 && motionAnchorCount == 0 {
			out.Reason = "超过 4 小时零活动且无翻身锚点，判定为空房"
			return out
		}
	}

	// 3. Initial per-minute stage classification
	labels := make([]string, n)
	for i := 0; i < n; i++ {
		if isAway[i] {
			labels[i] = "away"
			continue
		}
		if i < onset || i >= wakeup {
			labels[i] = "awake"
			continue
		}
		if isAwake[i] || e5[i] >= 0.45 {
			labels[i] = "waso"
			continue
		}
		lo := i - 2
		if lo < onset {
			lo = onset
		}
		hi := i + 3
		if hi > wakeup {
			hi = wakeup
		}
		winTurns := 0
		winMeanSum := 0.0
		for k := lo; k < hi; k++ {
			if isTurn[k] {
				winTurns++
			}
			mean := mins[k].MeanScore
			if mean == 0 && mins[k].PeakScore > 0 {
				mean = mins[k].PeakScore * 0.45
			}
			winMeanSum += mean
		}
		winMean := winMeanSum / float64(hi-lo)
		if winTurns == 0 && winMean < 0.40*tMicro && mins[i].MicroSec <= 5 {
			labels[i] = "deep"
		} else {
			labels[i] = "light"
		}
	}

	// 3b. 3-minute majority smoothing inside [onset, wakeup):
	// absorb 1-min isolated waso into light, and smooth 1-min isolated deep/light blips
	smoothed := append([]string(nil), labels...)
	for i := onset + 1; i < wakeup-1; i++ {
		if labels[i] == "waso" && labels[i-1] != "waso" && labels[i+1] != "waso" {
			smoothed[i] = "light"
		}
	}
	labels = append([]string(nil), smoothed...)
	for i := onset + 1; i < wakeup-1; i++ {
		if (labels[i] == "deep" || labels[i] == "light") && labels[i-1] == labels[i+1] && (labels[i-1] == "deep" || labels[i-1] == "light") {
			smoothed[i] = labels[i-1]
		}
	}
	labels = smoothed

	// 4. Aggregate metrics, discrete turns, WASO bouts, and RLE stage segments
	deepM, lightM, wasoM, turns := 0, 0, 0, 0
	lastTurn := -10
	var wasoBouts []SleepWasoBout
	wasoStart := -1

	for i := onset; i < wakeup; i++ {
		switch labels[i] {
		case "deep":
			deepM++
		case "light":
			lightM++
		case "waso":
			wasoM++
		}
		if labels[i] == "waso" {
			if wasoStart < 0 {
				wasoStart = i
			}
		} else if wasoStart >= 0 {
			if i-wasoStart >= 2 {
				wasoBouts = append(wasoBouts, SleepWasoBout{
					Start: time.Unix(mins[wasoStart].Ts, 0).In(loc).Format("15:04"),
					End:   time.Unix(mins[i-1].Ts, 0).In(loc).Format("15:04"),
					Min:   i - wasoStart,
				})
			}
			wasoStart = -1
		}
		if labels[i] != "waso" && isTurn[i] {
			if i-lastTurn >= 3 {
				turns++
			}
			lastTurn = i
		}
	}
	if wasoStart >= 0 && wakeup-wasoStart >= 2 {
		wasoBouts = append(wasoBouts, SleepWasoBout{
			Start: time.Unix(mins[wasoStart].Ts, 0).In(loc).Format("15:04"),
			End:   time.Unix(mins[wakeup-1].Ts, 0).In(loc).Format("15:04"),
			Min:   wakeup - wasoStart,
		})
	}

	// Build RLE stage segments across all available night minutes
	var segs []SleepStageSeg
	segStart := 0
	for i := 1; i <= n; i++ {
		if i == n || labels[i] != labels[segStart] {
			segs = append(segs, SleepStageSeg{
				Stage:   labels[segStart],
				StartTs: mins[segStart].Ts,
				EndTs:   mins[i-1].Ts + 60,
				Min:     i - segStart,
			})
			segStart = i
		}
	}

	tib := wakeup - onset
	tst := deepM + lightM
	eff := float64(tst) / math.Max(1, float64(tib))
	deepPct := float64(deepM) / math.Max(1, float64(tst))
	hrs := float64(tst) / 60.0
	turnsPerHr := float64(turns) / math.Max(0.5, hrs)

	// Deterministic 0-100 sleep quality score
	var sDur float64
	switch {
	case hrs >= 7.0 && hrs <= 8.5:
		sDur = 35.0
	case hrs < 7.0:
		sDur = math.Max(0.0, 35.0-(7.0-hrs)*7.5)
	default:
		sDur = math.Max(20.0, 35.0-(hrs-8.5)*5.0)
	}
	sEff := eff*20.0 + math.Min(1.0, deepPct/0.55)*15.0
	sRest := math.Max(0.0, math.Min(20.0, 20.0-math.Max(0.0, turnsPerHr-2.5)*3.0))

	onsetTime := time.Unix(mins[onset].Ts, 0).In(loc)
	onHr := float64(onsetTime.Hour()) + float64(onsetTime.Minute())/60.0
	if onHr < 12.0 {
		onHr += 24.0
	}
	var sReg float64
	switch {
	case onHr >= 22.5 && onHr <= 24.5:
		sReg = 10.0
	case onHr > 24.5:
		sReg = math.Max(0.0, 10.0-(onHr-24.5)*4.0)
	default:
		sReg = math.Max(0.0, 10.0-(22.5-onHr)*4.0)
	}

	wakeIdx := wakeup
	if wakeIdx >= n {
		wakeIdx = n - 1
	}
	wakeTs := mins[wakeIdx].Ts
	if wakeup == n {
		wakeTs += 60
	}
	stillSleeping := !sealed && (n-wakeup) < 10 && now.Unix()-wakeTs < 15*60

	out.Available = true
	out.Onset = onsetTime.Format("15:04")
	out.Wakeup = time.Unix(wakeTs, 0).In(loc).Format("15:04")
	out.OnsetTs = mins[onset].Ts
	out.WakeupTs = wakeTs
	out.StillSleeping = stillSleeping
	out.TIBMin = tib
	out.TSTMin = tst
	out.TSTHours = math.Round(hrs*100) / 100
	out.DeepMin = deepM
	out.LightMin = lightM
	out.WasoMin = wasoM
	out.EfficiencyPct = math.Round(eff*1000) / 10
	out.DeepPct = math.Round(deepPct*1000) / 10
	out.Turns = turns
	out.TurnsPerHr = math.Round(turnsPerHr*100) / 100
	out.WasoBouts = wasoBouts
	out.Score = int(math.Round(sDur + sEff + sRest + sReg))
	out.Breakdown = SleepBreakdown{
		Duration:       math.Round(sDur*10) / 10,
		ContinuityDeep: math.Round(sEff*10) / 10,
		Restlessness:   math.Round(sRest*10) / 10,
		Regularity:     math.Round(sReg*10) / 10,
	}
	out.Stages = segs
	return out
}

func (s *Server) computeSleepSummary(now time.Time) SleepSummary {
	cfg := s.getConfig().Radar
	re := s.radar
	if re == nil {
		return SleepSummary{Reason: "雷达未初始化"}
	}
	re.mu.Lock()
	hist := make([]RadarMinute, len(re.histPoints), len(re.histPoints)+1)
	copy(hist, re.histPoints)
	if re.minBucketTs > 0 && re.minCnt > 0 {
		hist = append(hist, RadarMinute{
			Ts:        re.minBucketTs,
			PeakScore: re.minPeak,
			OccSec:    re.minOccSec,
			MeanScore: math.Round((re.minSum/float64(re.minCnt))*100) / 100,
			MicroSec:  re.minMicroSec,
			ActiveSec: re.minActiveSec,
			HomeMask:  re.minHomeMask,
		})
	}
	re.mu.Unlock()
	return analyzeSleep(hist, cfg, now, sleepLocation())
}

func (s *Server) handleRadarSleep(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, r, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	writeJSON(w, r, http.StatusOK, s.computeSleepSummary(time.Now()))
}
