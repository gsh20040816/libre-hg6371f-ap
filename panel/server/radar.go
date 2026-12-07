package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"math/cmplx"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	radarMaxWindow       = 40              // up to 40 frames (4.0s @ 10 Hz or 20 frames = 4.0s @ 5 Hz)
	radarLiveMax         = 120             // 120 x 1s = 2 min real-time curve
	radarHistMax         = 1440            // 24h x 1 min summary (zero NAND writes)
	radarEventsMax       = 50
	radarReentryGrace    = 5 * time.Minute // grace window after occupied->empty for moderate seated re-entry
	radarMaxRawSubs      = 4               // max concurrent /api/radar/raw NDJSON stream clients
	radarMaxTargets      = 8               // practical cap (wl.ko hardware max is 11 per radio)
	radarFreshWindow     = 5 * time.Second // target frame freshness window for fusion
	radarFusionConsensus = "consensus"     // anti-through-wall: dual-link consensus or strong single-link
	radarFusionMax       = "max"           // highest sensitivity: max score across active targets
	radarFusionWeighted  = "weighted"      // balanced: 0.65*top1 + 0.35*top2
)

type radarRawRecord struct {
	TsMs     int64     `json:"ts_ms"`
	Radio    string    `json:"radio,omitempty"`
	MAC      string    `json:"mac,omitempty"`
	RSSI0    int       `json:"rssi0"`
	RSSI1    int       `json:"rssi1"`
	Chanspec uint16    `json:"chanspec"`
	Score    float64   `json:"score"`
	Occupied bool      `json:"occ"`
	IQ       [56]int16 `json:"iq"`
}

type RadarPoint struct {
	Ts       int64   `json:"ts"`
	Score    float64 `json:"score"`
	AmpMAD   float64 `json:"amp_mad"`
	PhaseMAD float64 `json:"phase_mad"`
	State    string  `json:"state"`
	Occupied bool    `json:"occupied"`
}

type RadarMinute struct {
	Ts        int64   `json:"ts"`
	PeakScore float64 `json:"peak_score"`
	OccSec    int     `json:"occ_sec"`
	MeanScore float64 `json:"mean_score,omitempty"`
	MicroSec  int     `json:"micro_sec,omitempty"`
	ActiveSec int     `json:"active_sec,omitempty"`
	HomeMask  uint8   `json:"home_mask,omitempty"`
}

type RadarEvent struct {
	Ts        int64   `json:"ts"`
	From      string  `json:"from"`
	To        string  `json:"to"`
	PeakScore float64 `json:"peak_score"`
	Detail    string  `json:"detail"`
}

type RadarCandidate struct {
	Iface   string `json:"iface"`
	Radio   string `json:"radio,omitempty"`
	Band    string `json:"band,omitempty"`
	IsGuest bool   `json:"is_guest,omitempty"`
	MAC     string `json:"mac"`
	Note    string `json:"note"`
	RSSI    int    `json:"rssi"`
}

type RadarTargetStatus struct {
	MAC              string  `json:"mac"`
	Label            string  `json:"label"`
	Iface            string  `json:"iface"`
	Radio            string  `json:"radio"`
	BSS              string  `json:"bss"`
	Online           bool    `json:"online"`
	Armed            bool    `json:"armed"`
	State            string  `json:"state"`
	Score            float64 `json:"score"`
	AmpMAD           float64 `json:"amp_mad"`
	PhaseMAD         float64 `json:"phase_mad"`
	RSSI0            int     `json:"rssi0"`
	RSSI1            int     `json:"rssi1"`
	Chanspec         string  `json:"chanspec"`
	Frames           uint64  `json:"frames"`
	LastFrameSec     int     `json:"last_frame_sec"`
	Calibrated       bool    `json:"calibrated"`
	BaselineStale    bool    `json:"baseline_stale"`
	BaselineChanspec string  `json:"baseline_chanspec,omitempty"`
}

type radarFrame struct {
	ts    time.Time
	a0    [14]float64
	a1    [14]float64
	pdiff [14]float64
}

type radarTargetState struct {
	mac         string
	radio       string
	bss         string
	online      bool
	armed       bool
	frames      uint64
	lastFrameAt time.Time
	rssi0       int
	rssi1       int
	chanspec    uint16

	rawRing [radarMaxWindow]radarFrame
	smRing  [radarMaxWindow]radarFrame
	ringLen int
	ringIdx int

	score    float64
	ampMAD   float64
	phaseMAD float64
	state    string // "empty" | "micro" | "motion" | "waiting"

	calFeats [][6]float64
}

type radioRadarState struct {
	reloadCh       chan struct{}
	sessionDone    chan struct{}
	armedMACs      map[string]bool
	netlinkProto   int
	faultMsg       string
	scanPauseUntil time.Time
}

type radarEngine struct {
	mu           sync.Mutex
	radios       map[string]*radioRadarState // "wl0", "wl1"
	targets      map[string]*radarTargetState
	suspendCount map[string]int

	netlinkProto int
	frames       uint64
	lastFrameAt  time.Time
	rssi0        int
	rssi1        int
	chanspec     uint16

	score       float64
	ampMAD      float64
	phaseMAD    float64
	state       string // "empty" | "micro" | "motion" | "waiting" | "dma_fault"
	occupied       bool
	occUntil       time.Time
	occPeak        float64
	lastEmptyAt    time.Time // timestamp of last occupied -> empty transition (drives reentry grace)
	lastOccupiedAt time.Time // last timestamp room was occupied (guards empty -> sleeping)
	sleeping       bool      // true while night sleep is active; suppresses noisy midnight rollover events
	evMotion       float64   // leaky-bucket motion evidence (seconds)
	evMicro        float64   // leaky-bucket sustained micro evidence (seconds)
	lastEvalAt     time.Time

	secBucketTs int64
	secPeak     float64
	secAmp      float64
	secPhase    float64
	secState    string
	secOcc      bool
	livePoints  []RadarPoint

	minBucketTs  int64
	minPeak      float64
	minOccSec    int
	minSum       float64
	minCnt       int
	minMicroSec  int
	minActiveSec int
	minHomeMask  uint8
	histPoints   []RadarMinute
	events       []RadarEvent

	calActive    bool
	calStart     time.Time
	calDur       time.Duration
	calTargetMAC string // empty = calibrate all active targets simultaneously
	calLastMsg   string

	faultMsg        string
	unknownMACLogged map[string]bool
	rawSubs         map[chan radarRawRecord]string // channel -> optional MAC filter
}

func newRadioRadarState() *radioRadarState {
	return &radioRadarState{
		reloadCh:  make(chan struct{}, 1),
		armedMACs: make(map[string]bool),
	}
}

func newRadarEngine() *radarEngine {
	return &radarEngine{
		radios: map[string]*radioRadarState{
			"wl0": newRadioRadarState(),
			"wl1": newRadioRadarState(),
		},
		targets:          make(map[string]*radarTargetState),
		suspendCount:     make(map[string]int),
		state:            "empty",
		unknownMACLogged: make(map[string]bool),
		rawSubs:          make(map[chan radarRawRecord]string),
	}
}

func radarParentRadio(iface string) string {
	switch strings.TrimSpace(iface) {
	case "wl0", "wl0.1":
		return "wl0"
	case "wl1", "wl1.1":
		return "wl1"
	default:
		return ""
	}
}

func radarValidIfaceFilter(iface string) string {
	switch strings.TrimSpace(iface) {
	case "wl0", "wl0.1", "wl1", "wl1.1":
		return strings.TrimSpace(iface)
	default:
		return "auto"
	}
}

func radarValidFusionMode(mode string) string {
	switch strings.TrimSpace(strings.ToLower(mode)) {
	case radarFusionMax:
		return radarFusionMax
	case radarFusionWeighted:
		return radarFusionWeighted
	case radarFusionConsensus:
		return radarFusionConsensus
	default:
		return radarFusionConsensus
	}
}

func normalizeRadarConfig(rc RadarConfig) RadarConfig {
	rc.FusionMode = radarValidFusionMode(rc.FusionMode)
	if rc.IntervalMs < 100 || rc.IntervalMs > 2000 {
		rc.IntervalMs = 200
	}
	if rc.MicroThresh <= 0 {
		rc.MicroThresh = 3.5
	}
	if rc.MotionThresh <= rc.MicroThresh {
		rc.MotionThresh = math.Round(math.Max(rc.MicroThresh*2.5, 12.0)*10) / 10
	}
	if rc.ConfirmSec < 1 || rc.ConfirmSec > 15 {
		rc.ConfirmSec = 2
	}
	if rc.HoldSec < 5 || rc.HoldSec > 600 {
		rc.HoldSec = 30
	}
	rc.WebhookURL = strings.TrimSpace(rc.WebhookURL)
	rc.TargetMAC = strings.ToUpper(strings.TrimSpace(rc.TargetMAC))

	// Backward compatibility: migrate single legacy target_mac into Targets if Targets is empty.
	inTargets := rc.Targets
	if len(inTargets) == 0 && reMAC.MatchString(rc.TargetMAC) {
		var base *RadarBaseline
		if rc.Baseline != nil {
			b := *rc.Baseline
			base = &b
		}
		inTargets = []RadarTarget{{
			MAC:      rc.TargetMAC,
			Iface:    radarValidIfaceFilter(rc.Iface),
			Baseline: base,
		}}
	}

	seen := make(map[string]bool, len(inTargets))
	out := make([]RadarTarget, 0, len(inTargets))
	for _, t := range inTargets {
		mac := strings.ToUpper(strings.TrimSpace(t.MAC))
		if !reMAC.MatchString(mac) || seen[mac] {
			continue
		}
		seen[mac] = true
		var base *RadarBaseline
		if t.Baseline != nil {
			b := *t.Baseline
			base = &b
		} else if mac == rc.TargetMAC && rc.Baseline != nil {
			b := *rc.Baseline
			base = &b
		}
		out = append(out, RadarTarget{
			MAC:      mac,
			Label:    strings.TrimSpace(t.Label),
			Iface:    radarValidIfaceFilter(t.Iface),
			Baseline: base,
		})
		if len(out) >= radarMaxTargets {
			break
		}
	}
	rc.Targets = out

	// Keep legacy fields synchronized with Targets[0] so old API/MQTT/state consumers keep working.
	if len(out) > 0 {
		rc.TargetMAC = out[0].MAC
		if p := radarParentRadio(out[0].Iface); p != "" {
			rc.Iface = p
		} else if rc.Iface != "wl0" && rc.Iface != "wl1" && rc.Iface != "auto" {
			rc.Iface = "auto"
		}
		if out[0].Baseline != nil {
			b := *out[0].Baseline
			rc.Baseline = &b
		} else {
			rc.Baseline = nil
		}
	} else {
		rc.TargetMAC = ""
		if rc.Iface != "wl0" && rc.Iface != "wl1" && rc.Iface != "auto" {
			rc.Iface = "auto"
		}
		rc.Baseline = nil
	}
	return rc
}

// matchTargetsOnRadio filters cfg.Targets against live assocMap (MAC -> BSS) on radio ("wl0" or "wl1").
func matchTargetsOnRadio(cfg RadarConfig, radio string, assoc map[string]string) (macs []string, bssByMAC map[string]string) {
	bssByMAC = make(map[string]string)
	for _, tc := range cfg.Targets {
		bss, ok := assoc[tc.MAC]
		if !ok {
			continue
		}
		// Respect explicit interface filter when specified; "auto" follows across all BSSes/radios.
		if tc.Iface != "" && tc.Iface != "auto" {
			if tc.Iface == "wl0" || tc.Iface == "wl1" {
				if radarParentRadio(bss) != tc.Iface {
					continue
				}
			} else if bss != tc.Iface {
				continue
			}
		}
		if radarParentRadio(bss) != radio {
			continue
		}
		macs = append(macs, tc.MAC)
		bssByMAC[tc.MAC] = bss
	}
	sort.Strings(macs)
	return macs, bssByMAC
}

func sameStringSlice(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func (r *radarEngine) notifyReload() {
	for _, rs := range r.radios {
		select {
		case rs.reloadCh <- struct{}{}:
		default:
		}
	}
}

func (r *radarEngine) notifyRadioReload(radio string) {
	if rs, ok := r.radios[radio]; ok {
		select {
		case rs.reloadCh <- struct{}{}:
		default:
		}
	}
}

func (r *radarEngine) isSuspended(iface string) bool {
	radio := radarParentRadio(iface)
	if radio == "" {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.suspendCount[radio] > 0
}

func (r *radarEngine) getOrCreateTargetLocked(mac string) *radarTargetState {
	ts, ok := r.targets[mac]
	if !ok {
		ts = &radarTargetState{
			mac:   mac,
			state: "waiting",
		}
		r.targets[mac] = ts
	}
	return ts
}

// expireOccupiedIfDueLocked preserves occupancy across brief target STA reconnects or
// radio reloads, and emits a proper occupied->empty transition if hold_sec actually expires.
func (r *radarEngine) expireOccupiedIfDueLocked(cfg RadarConfig, now time.Time, reason string) map[string]any {
	if !r.occupied || r.occUntil.IsZero() || !now.After(r.occUntil) {
		return nil
	}
	peak := r.occPeak
	r.occupied = false
	r.lastEmptyAt = now
	r.evMotion = 0
	r.evMicro = 0
	r.occPeak = 0
	r.events = append(r.events, RadarEvent{
		Ts:        now.Unix(),
		From:      "occupied",
		To:        "empty",
		PeakScore: math.Round(peak*100) / 100,
		Detail:    fmt.Sprintf("%s且超过 %d 秒，本轮峰值 %.2f", reason, cfg.HoldSec, peak),
	})
	if len(r.events) > radarEventsMax {
		r.events = append([]RadarEvent(nil), r.events[len(r.events)-radarEventsMax:]...)
	}
	if strings.HasPrefix(cfg.WebhookURL, "http://") || strings.HasPrefix(cfg.WebhookURL, "https://") {
		return map[string]any{
			"event":      "csi_presence",
			"state":      "empty",
			"score":      0.0,
			"peak_score": math.Round(peak*100) / 100,
			"iface":      cfg.Iface,
			"target_mac": cfg.TargetMAC,
			"ts":         now.Unix(),
		}
	}
	return nil
}

// suspendRadar disarms CSIMON on radio and blocks re-arming until resumeRadar is called.
// Broadcom wl.ko on PCIe BCM6710 (wl0) can lock up its M2M DMA ring (xfer_to_ddr_fail 100%)
// if wl down / hostapd restart runs while CSIMON is actively armed.
func (s *Server) suspendRadar(iface string) {
	if s.radar == nil || iface == "" {
		return
	}
	radio := radarParentRadio(iface)
	if radio == "" {
		return
	}
	re := s.radar
	re.mu.Lock()
	re.suspendCount[radio]++
	rs := re.radios[radio]
	var doneCh chan struct{}
	var armedList []string
	if rs != nil {
		doneCh = rs.sessionDone
		for mac := range rs.armedMACs {
			armedList = append(armedList, mac)
		}
	}
	re.mu.Unlock()

	re.notifyRadioReload(radio)
	if doneCh != nil {
		select {
		case <-doneCh:
		case <-time.After(3 * time.Second):
		}
	}
	s.disarmRadioCSIMON(radio, armedList)
}

func (s *Server) resumeRadar(iface string) {
	if s.radar == nil || iface == "" {
		return
	}
	radio := radarParentRadio(iface)
	if radio == "" {
		return
	}
	re := s.radar
	re.mu.Lock()
	if re.suspendCount[radio] > 0 {
		re.suspendCount[radio]--
	}
	re.mu.Unlock()
	re.notifyRadioReload(radio)
}

func (s *Server) shutdownRadar() {
	s.suspendRadar("wl0")
	s.suspendRadar("wl1")
}

type csimonStats struct {
	nullCnt    uint64
	ddrCnt     uint64
	ddrFailCnt uint64
	ackFailCnt uint64
}

func parseCSIMONStats(out string) csimonStats {
	var st csimonStats
	inAgg := false
	for _, line := range strings.Split(out, "\n") {
		trim := strings.TrimSpace(line)
		if strings.HasPrefix(trim, "Aggregate Statistics") {
			inAgg = true
			continue
		}
		if strings.HasPrefix(trim, "Per-client Statistics") {
			break
		}
		if !inAgg {
			continue
		}
		fields := strings.Fields(trim)
		for i := 0; i+1 < len(fields); i += 2 {
			v, err := strconv.ParseUint(fields[i+1], 10, 64)
			if err != nil {
				continue
			}
			switch fields[i] {
			case "null_frm_cnt":
				st.nullCnt = v
			case "xfer_to_ddr_cnt":
				st.ddrCnt = v
			case "xfer_to_ddr_fail_cnt":
				st.ddrFailCnt = v
			case "ack_fail_cnt":
				st.ackFailCnt = v
			}
		}
	}
	return st
}

func parseCSIMONClients(out string) []string {
	var clients []string
	inClients := false
	for _, line := range strings.Split(out, "\n") {
		trim := strings.TrimSpace(line)
		if strings.HasPrefix(trim, "Per-client Statistics") {
			inClients = true
			continue
		}
		if strings.HasPrefix(trim, "More Details") {
			break
		}
		if !inClients || trim == "" || strings.HasPrefix(trim, "-") {
			continue
		}
		fields := strings.Fields(trim)
		if len(fields) >= 1 {
			mac := strings.ToUpper(fields[0])
			if reMAC.MatchString(mac) {
				clients = append(clients, mac)
			}
		}
	}
	return clients
}

func (s *Server) readCSIMONStats(radio string) csimonStats {
	if radio == "" {
		return csimonStats{}
	}
	return parseCSIMONStats(runCmd(2*time.Second, "wl", "-i", radio, "dump", "csimon"))
}

// pauseForScan blanks CSI ingestion on radio while wl -i <radio> scan hops off-channel
// and clears the sliding rings of targets on that radio so pre/post-scan frames never mix.
func (r *radarEngine) pauseForScan(iface string, dur time.Duration) {
	radio := radarParentRadio(iface)
	if radio == "" {
		return
	}
	r.mu.Lock()
	if rs := r.radios[radio]; rs != nil {
		until := time.Now().Add(dur)
		if until.After(rs.scanPauseUntil) {
			rs.scanPauseUntil = until
		}
	}
	anyOnRadio := false
	for _, ts := range r.targets {
		if ts.radio == radio {
			ts.ringLen = 0
			ts.ringIdx = 0
			anyOnRadio = true
		}
	}
	if anyOnRadio {
		r.evMotion = 0
		r.evMicro = 0
		r.lastEvalAt = time.Time{}
	}
	r.mu.Unlock()
}

func (s *Server) detectCSIMONProto(radio string) int {
	out := runCmd(2*time.Second, "wl", "-i", radio, "dump", "csimon")
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, "Netlink subsystem for CSIMON:") {
			parts := strings.Split(line, ":")
			if len(parts) >= 2 {
				if v, err := strconv.Atoi(strings.TrimSpace(parts[len(parts)-1])); err == nil {
					return v
				}
			}
		}
	}
	return -1
}

// radioBSSList returns existing BSS interfaces belonging to radio ("wl0" -> wl0, wl0.1; "wl1" -> wl1, wl1.1).
func (s *Server) radioBSSList(radio string) []string {
	cands := []string{radio, radio + ".1"}
	out := make([]string, 0, len(cands))
	for _, bss := range cands {
		if _, err := os.Stat("/sys/class/net/" + bss); err == nil {
			out = append(out, bss)
		}
	}
	if len(out) == 0 {
		return []string{radio}
	}
	return out
}

// allWirelessIfaces returns all active wireless BSS interfaces across both radios.
func (s *Server) allWirelessIfaces() []string {
	out := make([]string, 0, 4)
	for _, radio := range []string{"wl0", "wl1"} {
		out = append(out, s.radioBSSList(radio)...)
	}
	return out
}

// assocMapForRadio returns MAC -> BSS interface for every STA currently associated on radio (primary + guest/IoT BSS).
func (s *Server) assocMapForRadio(radio string) map[string]string {
	res := make(map[string]string)
	for _, bss := range s.radioBSSList(radio) {
		out := runCmd(2*time.Second, "wl", "-i", bss, "assoclist")
		for _, line := range strings.Split(out, "\n") {
			f := strings.Fields(line)
			if len(f) >= 2 && f[0] == "assoclist" && reMAC.MatchString(f[1]) {
				res[strings.ToUpper(f[1])] = bss
			}
		}
	}
	return res
}

func (s *Server) isSTAAssociated(iface, mac string) bool {
	if iface == "" || mac == "" {
		return false
	}
	want := strings.ToUpper(mac)
	if iface == "wl0" || iface == "wl1" {
		_, ok := s.assocMapForRadio(iface)[want]
		return ok
	}
	out := runCmd(2*time.Second, "wl", "-i", iface, "assoclist")
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) >= 2 && strings.ToUpper(f[1]) == want {
			return true
		}
	}
	return false
}

func (s *Server) isCSIMONActive(radio string) bool {
	out := runCmd(2*time.Second, "wl", "-i", radio, "dump", "csimon")
	return strings.Contains(out, "CSI Monitor: 1")
}

// armRadioCSIMON arms CSIMON on parent radio for a non-empty list of associated MACs.
func (s *Server) armRadioCSIMON(radio string, macs []string, intervalMs int) {
	if radio == "" || len(macs) == 0 {
		return
	}
	dump := runCmd(2*time.Second, "wl", "-i", radio, "dump", "csimon")
	if strings.Contains(dump, "CSI Monitor: 1") {
		_ = runCmd(3*time.Second, "wl", "-i", radio, "csimon", "disable")
	}
	wantSet := make(map[string]bool, len(macs))
	for _, m := range macs {
		wantSet[strings.ToUpper(m)] = true
	}
	for _, cur := range parseCSIMONClients(dump) {
		if !wantSet[cur] {
			_ = runCmd(3*time.Second, "wl", "-i", radio, "csimon", "del", cur)
		}
	}
	intStr := strconv.Itoa(intervalMs)
	for _, m := range macs {
		_ = runCmd(3*time.Second, "wl", "-i", radio, "csimon", "add", strings.ToUpper(m), intStr, "enable")
	}
	_ = runCmd(3*time.Second, "wl", "-i", radio, "csimon", "enable")
}

func (s *Server) disarmRadioCSIMON(radio string, knownMACs []string) {
	if radio == "" {
		return
	}
	dump := runCmd(2*time.Second, "wl", "-i", radio, "dump", "csimon")
	if strings.Contains(dump, "CSI Monitor: 1") {
		_ = runCmd(3*time.Second, "wl", "-i", radio, "csimon", "disable")
	}
	delSet := make(map[string]bool)
	for _, m := range knownMACs {
		if m != "" {
			delSet[strings.ToUpper(m)] = true
		}
	}
	for _, m := range parseCSIMONClients(dump) {
		delSet[m] = true
	}
	for m := range delSet {
		_ = runCmd(3*time.Second, "wl", "-i", radio, "csimon", "del", m)
	}
}

func medianFloat64(xs []float64) float64 {
	n := len(xs)
	if n == 0 {
		return 0
	}
	cp := make([]float64, n)
	copy(cp, xs)
	sort.Float64s(cp)
	if n%2 == 1 {
		return cp[n/2]
	}
	return 0.5 * (cp[n/2-1] + cp[n/2])
}

func pctFloat64(xs []float64, p float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	cp := make([]float64, len(xs))
	copy(cp, xs)
	sort.Float64s(cp)
	idx := int(math.Round((p / 100.0) * float64(len(cp)-1)))
	if idx < 0 {
		idx = 0
	}
	if idx >= len(cp) {
		idx = len(cp) - 1
	}
	return cp[idx]
}

func radarIQRFloor(med float64) float64 {
	f := med * 0.25
	if f < 0.35 {
		f = 0.35
	}
	return f
}

func defaultRadarBaseline() RadarBaseline {
	return RadarBaseline{
		Med: [6]float64{3.5, 1.5, 2.5, 0.25, 0.15, 0.25},
		IQR: [6]float64{0.88, 0.38, 0.9, 0.35, 0.35, 0.35},
	}
}

func effectiveRadarBaseline(b *RadarBaseline) RadarBaseline {
	if b == nil {
		return defaultRadarBaseline()
	}
	out := *b
	for i := 0; i < 6; i++ {
		if floor := radarIQRFloor(out.Med[i]); out.IQR[i] < floor {
			out.IQR[i] = floor
		}
	}
	return out
}

func radarWindowParams(intervalMs int) (winLen, smoothLen int) {
	if intervalMs < 100 {
		intervalMs = 200
	}
	winLen = int(math.Round(4000.0 / float64(intervalMs)))
	if winLen < 12 {
		winLen = 12
	}
	if winLen > radarMaxWindow {
		winLen = radarMaxWindow
	}
	smoothLen = int(math.Round(600.0 / float64(intervalMs)))
	if smoothLen < 3 {
		smoothLen = 3
	}
	if smoothLen > 5 {
		smoothLen = 5
	}
	return winLen, smoothLen
}

func wrapDeg(d float64) float64 {
	for d > 180 {
		d -= 360
	}
	for d < -180 {
		d += 360
	}
	return d
}

// sortFloat64InPlace sorts small fixed slices via insertion sort with zero heap allocations.
func sortFloat64InPlace(xs []float64) {
	for i := 1; i < len(xs); i++ {
		v := xs[i]
		j := i - 1
		for j >= 0 && xs[j] > v {
			xs[j+1] = xs[j]
			j--
		}
		xs[j+1] = v
	}
}

func pctSorted(sorted []float64, p float64) float64 {
	n := len(sorted)
	if n == 0 {
		return 0
	}
	idx := int(math.Round((p / 100.0) * float64(n-1)))
	if idx < 0 {
		idx = 0
	}
	if idx >= n {
		idx = n - 1
	}
	return sorted[idx]
}

func lag1ACF(seq []float64) float64 {
	n := len(seq)
	if n < 4 {
		return 0
	}
	var sum float64
	for _, x := range seq {
		sum += x
	}
	mu := sum / float64(n)
	var v, cov float64
	prev := seq[0] - mu
	v += prev * prev
	for i := 1; i < n; i++ {
		cur := seq[i] - mu
		v += cur * cur
		cov += prev * cur
		prev = cur
	}
	if v < 1e-12 {
		return 0
	}
	return cov / v
}

func top4Mean(xs []float64) float64 {
	var top [4]float64
	for _, v := range xs {
		if v > top[3] {
			top[3] = v
			for i := 3; i > 0 && top[i] > top[i-1]; i-- {
				top[i], top[i-1] = top[i-1], top[i]
			}
		}
	}
	return 0.25 * (top[0] + top[1] + top[2] + top[3])
}

// computeRadarFeatures computes the 6 presence features over a chronological window of winLen frames:
//   f[0]: RX0 top-4 subcarrier smoothed P75 amplitude deviation (*1000)
//   f[1]: RX1 top-4 subcarrier smoothed P75 amplitude deviation (*1000)
//   f[2]: Inter-antenna phase top-4 subcarrier smoothed P75 deviation (deg)
//   f[3]: RX0 mean coherent energy = mean_k(max(0, ACF1_raw(a0[k])) * P75_smooth(a0[k])*1000)
//   f[4]: RX1 mean coherent energy = mean_k(max(0, ACF1_raw(a1[k])) * P75_smooth(a1[k])*1000)
//   f[5]: Phase mean coherent energy = mean_k(max(0, ACF1_raw(pdiff[k])) * P75_smooth(pdiff[k]))
func computeRadarFeatures(rawRing, smRing *[radarMaxWindow]radarFrame, ringIdx, winLen int) [6]float64 {
	var colBuf, devBuf, acfBuf [radarMaxWindow]float64
	col := colBuf[:winLen]
	dev := devBuf[:winLen]
	acfSeq := acfBuf[:winLen]

	var a0Sc, a1Sc [14]float64
	var phSc [10]float64
	var cohA0, cohA1, cohPh float64

	start := (ringIdx - winLen + radarMaxWindow) % radarMaxWindow

	for k := 0; k < 14; k++ {
		for j := 0; j < winLen; j++ {
			idx := (start + j) % radarMaxWindow
			col[j] = smRing[idx].a0[k]
			acfSeq[j] = rawRing[idx].a0[k]
		}
		sortFloat64InPlace(col)
		med0 := pctSorted(col, 50)
		for j := 0; j < winLen; j++ {
			dev[j] = math.Abs(col[j] - med0)
		}
		sortFloat64InPlace(dev)
		p75_0 := pctSorted(dev, 75) * 1000.0
		a0Sc[k] = p75_0
		if r := lag1ACF(acfSeq); r > 0 {
			cohA0 += r * p75_0
		}

		for j := 0; j < winLen; j++ {
			idx := (start + j) % radarMaxWindow
			col[j] = smRing[idx].a1[k]
			acfSeq[j] = rawRing[idx].a1[k]
		}
		sortFloat64InPlace(col)
		med1 := pctSorted(col, 50)
		for j := 0; j < winLen; j++ {
			dev[j] = math.Abs(col[j] - med1)
		}
		sortFloat64InPlace(dev)
		p75_1 := pctSorted(dev, 75) * 1000.0
		a1Sc[k] = p75_1
		if r := lag1ACF(acfSeq); r > 0 {
			cohA1 += r * p75_1
		}
	}

	for k := 2; k < 12; k++ {
		var sxS, syS, sxR, syR float64
		for j := 0; j < winLen; j++ {
			idx := (start + j) % radarMaxWindow
			ps := smRing[idx].pdiff[k]
			sxS += math.Cos(ps)
			syS += math.Sin(ps)
			pr := rawRing[idx].pdiff[k]
			sxR += math.Cos(pr)
			syR += math.Sin(pr)
		}
		refS := math.Atan2(syS, sxS)
		refR := math.Atan2(syR, sxR)
		for j := 0; j < winLen; j++ {
			idx := (start + j) % radarMaxWindow
			dev[j] = math.Abs(wrapDeg((smRing[idx].pdiff[k] - refS) * (180.0 / math.Pi)))
			acfSeq[j] = wrapDeg((rawRing[idx].pdiff[k] - refR) * (180.0 / math.Pi))
		}
		sortFloat64InPlace(dev)
		p75Ph := pctSorted(dev, 75)
		phSc[k-2] = p75Ph
		if r := lag1ACF(acfSeq); r > 0 {
			cohPh += r * p75Ph
		}
	}

	return [6]float64{
		top4Mean(a0Sc[:]),
		top4Mean(a1Sc[:]),
		top4Mean(phSc[:]),
		cohA0 / 14.0,
		cohA1 / 14.0,
		cohPh / 10.0,
	}
}

func scoreRadarFeatures(f [6]float64, base RadarBaseline) float64 {
	var zs [6]float64
	for c := 0; c < 6; c++ {
		iqr := base.IQR[c]
		if floor := radarIQRFloor(base.Med[c]); iqr < floor {
			iqr = floor
		}
		if d := f[c] - base.Med[c]; d > 0 {
			zs[c] = d / iqr
		}
	}
	var z1, z2 float64
	for _, z := range zs {
		if z > z1 {
			z2 = z1
			z1 = z
		} else if z > z2 {
			z2 = z
		}
	}
	return math.Round((0.65*z1+0.35*z2)*100) / 100
}

func radarReentryThresh(cfg RadarConfig) float64 {
	t := math.Round((cfg.MicroThresh+0.45*(cfg.MotionThresh-cfg.MicroThresh))*10) / 10
	if t < cfg.MicroThresh {
		t = cfg.MicroThresh
	}
	if t > cfg.MotionThresh {
		t = cfg.MotionThresh
	}
	return t
}

// fuseRadarScores combines per-target scores from active targets into:
//   - entryScore: used for empty -> occupied detection & display score
//   - holdScore:  used to sustain seated micro-motion when already occupied
func fuseRadarScores(scores []float64, mode string, motionThresh float64) (entryScore, holdScore float64) {
	return fuseRadarScoresWithBypass(scores, mode, motionThresh, motionThresh*2.0)
}

func fuseRadarScoresWithBypass(scores []float64, mode string, motionThresh, bypassThresh float64) (entryScore, holdScore float64) {
	if len(scores) == 0 {
		return 0, 0
	}
	if len(scores) == 1 {
		s := math.Round(scores[0]*100) / 100
		return s, s
	}
	var s1, s2 float64
	for _, v := range scores {
		if v > s1 {
			s2 = s1
			s1 = v
		} else if v > s2 {
			s2 = v
		}
	}
	holdScore = math.Round(s1*100) / 100
	switch radarValidFusionMode(mode) {
	case radarFusionMax:
		entryScore = s1
	case radarFusionWeighted:
		entryScore = 0.65*s1 + 0.35*s2
	default: // radarFusionConsensus: anti-through-wall
		if bypassThresh <= 0 {
			bypassThresh = motionThresh * 2.0
		}
		if s1 >= bypassThresh {
			entryScore = s1
		} else {
			entryScore = 0.40*s1 + 0.60*s2
		}
	}
	entryScore = math.Round(entryScore*100) / 100
	return entryScore, holdScore
}

func (r *radarEngine) evalPresenceFSM(score float64, cfg RadarConfig, now time.Time) (changed bool, fromS, toS, detail string, peak float64) {
	return r.evalPresenceFSMDual(score, score, cfg, now)
}

// evalPresenceFSMDual updates the decoupled occupancy state machine (caller holds r.mu):
//   - entryScore drives empty -> occupied (respecting multi-device consensus anti-through-wall fusion)
//   - holdScore  drives occupied micro-motion hold (any active device sustains seated presence)
func (r *radarEngine) evalPresenceFSMDual(entryScore, holdScore float64, cfg RadarConfig, now time.Time) (changed bool, fromS, toS, detail string, peak float64) {
	return r.evalPresenceFSMDualWithAway(entryScore, holdScore, cfg, now, false)
}

func (r *radarEngine) evalPresenceFSMDualWithAway(entryScore, holdScore float64, cfg RadarConfig, now time.Time, away bool) (changed bool, fromS, toS, detail string, peak float64) {
	prevOcc := r.occupied
	hold := time.Duration(cfg.HoldSec) * time.Second
	if hold < 5*time.Second {
		hold = 30 * time.Second
	}
	confirmSec := float64(cfg.ConfirmSec)
	if confirmSec < 1 {
		confirmSec = 2
	}
	effectiveHoldScore := holdScore
	fastTrackMult := 2.0
	if away {
		// When sta_monitor confirms all tracked devices are away, require fused consensus
		// for hold renewal, cap hold at 45s, and harden entry against brief IoT glitches.
		effectiveHoldScore = entryScore
		if hold > 45*time.Second {
			hold = 45 * time.Second
		}
		confirmSec *= 1.5
		fastTrackMult = 3.0
	}
	const microHoldConfirm = 0.95 // require ~1.0s sustained micro-motion to renew hold_sec (rejects <1s glitches)

	dt := float64(cfg.IntervalMs) / 1000.0
	if !r.lastEvalAt.IsZero() {
		dt = now.Sub(r.lastEvalAt).Seconds()
	}
	if dt < 0.05 {
		dt = 0.05
	} else if dt > 1.0 {
		dt = 1.0
	}
	r.lastEvalAt = now

	inGrace := !prevOcc && !r.lastEmptyAt.IsZero() && now.Sub(r.lastEmptyAt) <= radarReentryGrace
	reentryThresh := radarReentryThresh(cfg)

	if entryScore >= cfg.MotionThresh {
		mult := 1.0
		if entryScore >= cfg.MotionThresh*fastTrackMult {
			mult = 2.0
		}
		r.evMotion = math.Min(confirmSec, r.evMotion+dt*mult)
		r.evMicro = math.Min(microHoldConfirm, r.evMicro+dt)
	} else if inGrace && entryScore >= reentryThresh {
		r.evMotion = math.Min(confirmSec, r.evMotion+dt)
		r.evMicro = math.Min(microHoldConfirm, r.evMicro+dt)
	} else if effectiveHoldScore >= cfg.MicroThresh {
		r.evMotion = math.Max(0, r.evMotion-dt*0.5)
		r.evMicro = math.Min(microHoldConfirm, r.evMicro+dt)
	} else {
		r.evMotion = math.Max(0, r.evMotion-dt*1.0)
		r.evMicro = math.Max(0, r.evMicro-dt*1.0)
	}

	if !prevOcc {
		if r.evMotion >= confirmSec {
			r.occupied = true
			r.occUntil = now.Add(hold)
			r.occPeak = entryScore
			r.evMicro = microHoldConfirm
		}
	} else {
		if entryScore >= cfg.MotionThresh || r.evMicro >= microHoldConfirm {
			r.occUntil = now.Add(hold)
			peakCand := math.Max(entryScore, effectiveHoldScore)
			if peakCand > r.occPeak {
				r.occPeak = peakCand
			}
		} else {
			if maxUntil := now.Add(hold); r.occUntil.After(maxUntil) {
				r.occUntil = maxUntil
			}
			if now.After(r.occUntil) {
				r.occupied = false
				r.lastEmptyAt = now
				r.evMotion = 0
				r.evMicro = 0
			}
		}
	}

	if r.occupied == prevOcc {
		return false, "", "", "", 0
	}
	if r.occupied {
		r.occPeak = entryScore
		if inGrace && entryScore < cfg.MotionThresh {
			elapsed := int(now.Sub(r.lastEmptyAt).Seconds())
			r.lastEmptyAt = time.Time{}
			return true, "empty", "occupied", fmt.Sprintf("宽限重入触发 %.2f（宽限阈值 %.1f，距无人 %ds）", entryScore, reentryThresh, elapsed), entryScore
		}
		r.lastEmptyAt = time.Time{}
		return true, "empty", "occupied", fmt.Sprintf("触发分数 %.2f（阈值 %.1f）", entryScore, cfg.MotionThresh), entryScore
	}
	peak = r.occPeak
	r.occPeak = 0
	return true, "occupied", "empty", fmt.Sprintf("静止超过 %d 秒，本轮峰值 %.2f", int(hold.Seconds()), peak), peak
}

func formatMAC6(b []byte) string {
	return fmt.Sprintf("%02X:%02X:%02X:%02X:%02X:%02X", b[0], b[1], b[2], b[3], b[4], b[5])
}

func formatMAC6Swapped16(b []byte) string {
	return fmt.Sprintf("%02X:%02X:%02X:%02X:%02X:%02X", b[1], b[0], b[3], b[2], b[5], b[4])
}

func isZeroMAC(b []byte) bool {
	return b[0] == 0 && b[1] == 0 && b[2] == 0 && b[3] == 0 && b[4] == 0 && b[5] == 0
}

func findTargetInConfig(cfg RadarConfig, mac string) *RadarTarget {
	for i := range cfg.Targets {
		if cfg.Targets[i].MAC == mac {
			return &cfg.Targets[i]
		}
	}
	return nil
}

func computeBaselineFromFeats(feats [][6]float64, chanspec uint16) (RadarBaseline, []float64) {
	var newBase RadarBaseline
	nCal := len(feats)
	col := make([]float64, nCal)
	for c := 0; c < 6; c++ {
		for i := 0; i < nCal; i++ {
			col[i] = feats[i][c]
		}
		med := pctFloat64(col, 50)
		iqr := pctFloat64(col, 75) - pctFloat64(col, 25)
		if floor := radarIQRFloor(med); iqr < floor {
			iqr = floor
		}
		newBase.Med[c] = math.Round(med*10000) / 10000
		newBase.IQR[c] = math.Round(iqr*10000) / 10000
	}
	if chanspec != 0 {
		newBase.Chanspec = fmt.Sprintf("0x%04x", chanspec)
	}
	scores := make([]float64, nCal)
	for i := 0; i < nCal; i++ {
		scores[i] = scoreRadarFeatures(feats[i], newBase)
	}
	return newBase, scores
}

// ingestCSIPayload is the backward-compatible entry point (used by tests); it routes to ingestCSIPayloadForRadio.
func (s *Server) ingestCSIPayload(payload []byte) {
	s.ingestCSIPayloadForRadio("", payload)
}

// ingestCSIPayloadForRadio decodes a 2048-byte Broadcom CSIMON 1.1.0 Netlink payload,
// demultiplexes it by client MAC (payload[0x04:0x0a]) into per-target rings, and
// runs multi-device fusion + leaky-bucket occupancy FSM.
func (s *Server) ingestCSIPayloadForRadio(radio string, payload []byte) {
	if len(payload) < 0xd0 {
		return
	}
	chanspec := binary.LittleEndian.Uint16(payload[0x10:0x12])
	r0 := int(int8(payload[0x1c]))
	r1 := int(int8(payload[0x1d]))

	var h0, h1 [14]complex128
	var a0, a1 [14]float64
	var rawIQ [56]int16
	var norm0Sq, norm1Sq float64
	for i := 0; i < 28; i++ {
		off := 0x60 + i*4
		reI := int16(binary.LittleEndian.Uint16(payload[off : off+2]))
		imI := int16(binary.LittleEndian.Uint16(payload[off+2 : off+4]))
		rawIQ[i*2] = reI
		rawIQ[i*2+1] = imI
		z := complex(float64(reI), float64(imI))
		sc := i / 2
		if i%2 == 0 {
			h0[sc] = z
			amp := cmplx.Abs(z)
			a0[sc] = amp
			norm0Sq += amp * amp
		} else {
			h1[sc] = z
			amp := cmplx.Abs(z)
			a1[sc] = amp
			norm1Sq += amp * amp
		}
	}
	norm0 := math.Sqrt(norm0Sq)
	norm1 := math.Sqrt(norm1Sq)
	if norm0 < 1.0 || norm1 < 1.0 {
		return
	}

	var fr radarFrame
	fr.ts = time.Now()
	for k := 0; k < 14; k++ {
		fr.a0[k] = a0[k] / norm0
		fr.a1[k] = a1[k] / norm1
		// Inter-antenna conjugate phase cancels CFO/SFO/PDD/AGC
		fr.pdiff[k] = cmplx.Phase(h1[k] * cmplx.Conj(h0[k]))
	}

	cfg := normalizeRadarConfig(s.getConfig().Radar)
	winLen, smoothLen := radarWindowParams(cfg.IntervalMs)
	homeMask := s.currentHomeMask()
	re := s.radar

	// Demultiplex client MAC from CSIMON 1.1.0 header bytes [0x04..0x09].
	pktMAC := ""
	if !isZeroMAC(payload[4:10]) {
		mDirect := formatMAC6(payload[4:10])
		if findTargetInConfig(cfg, mDirect) != nil {
			pktMAC = mDirect
		} else {
			mSwap := formatMAC6Swapped16(payload[4:10])
			if findTargetInConfig(cfg, mSwap) != nil {
				pktMAC = mSwap
			} else {
				pktMAC = mDirect
			}
		}
	}

	var webhookPayload map[string]any
	var calDoneUpdates map[string]RadarBaseline
	var calDoneMicro, calDoneMotion float64
	calDone := false
	calUpdateThresholds := false
	radarChanged := false

	re.mu.Lock()
	if radio != "" {
		if rs := re.radios[radio]; rs != nil && fr.ts.Before(rs.scanPauseUntil) {
			re.mu.Unlock()
			return
		}
	}

	// Real CSIMON 1.1.0 frames always carry the 6-byte client MAC at payload[0x04:0x0a].
	// Drop any non-zero header MAC that does not match a configured target (filters out rare
	// DMA ring glitch frames cleanly even in single-target mode). Keep zero-MAC fallback for
	// synthetic/unit-test payloads.
	if pktMAC != "" && findTargetInConfig(cfg, pktMAC) == nil {
		if !re.unknownMACLogged[pktMAC] {
			re.unknownMACLogged[pktMAC] = true
			log.Printf("csi-radar: dropping unmatched CSIMON header MAC %s on %s", pktMAC, radio)
		}
		re.mu.Unlock()
		return
	}
	if pktMAC == "" {
		var fallback string
		if radio != "" {
			if rs := re.radios[radio]; rs != nil && len(rs.armedMACs) == 1 {
				for m := range rs.armedMACs {
					fallback = m
				}
			}
		}
		if fallback == "" && len(cfg.Targets) == 1 {
			fallback = cfg.Targets[0].MAC
		}
		if fallback == "" && len(cfg.Targets) == 0 {
			fallback = "DEFAULT"
		}
		if fallback == "" {
			re.mu.Unlock()
			return
		}
		pktMAC = fallback
	}

	ts := re.getOrCreateTargetLocked(pktMAC)
	if radio != "" {
		ts.radio = radio
	}
	ts.online = true
	ts.frames++
	ts.lastFrameAt = fr.ts
	ts.rssi0 = r0
	ts.rssi1 = r1
	ts.chanspec = chanspec

	re.frames++
	re.lastFrameAt = fr.ts

	// Store raw frame and build trailing low-pass smoothed frame for this target.
	ts.rawRing[ts.ringIdx] = fr
	ts.ringIdx = (ts.ringIdx + 1) % radarMaxWindow
	if ts.ringLen < radarMaxWindow {
		ts.ringLen++
	}
	m := smoothLen
	if ts.ringLen < m {
		m = ts.ringLen
	}
	var sm radarFrame
	sm.ts = fr.ts
	for k := 0; k < 14; k++ {
		var s0, s1, sx, sy float64
		for j := 0; j < m; j++ {
			slot := (ts.ringIdx - 1 - j + radarMaxWindow) % radarMaxWindow
			s0 += ts.rawRing[slot].a0[k]
			s1 += ts.rawRing[slot].a1[k]
			ph := ts.rawRing[slot].pdiff[k]
			sx += math.Cos(ph)
			sy += math.Sin(ph)
		}
		sm.a0[k] = s0 / float64(m)
		sm.a1[k] = s1 / float64(m)
		sm.pdiff[k] = math.Atan2(sy, sx)
	}
	ts.smRing[(ts.ringIdx-1+radarMaxWindow)%radarMaxWindow] = sm

	if ts.ringLen >= winLen {
		var tgtBase *RadarBaseline
		if tCfg := findTargetInConfig(cfg, pktMAC); tCfg != nil {
			tgtBase = tCfg.Baseline
		} else {
			tgtBase = cfg.Baseline
		}
		feats := computeRadarFeatures(&ts.rawRing, &ts.smRing, ts.ringIdx, winLen)
		tScore := scoreRadarFeatures(feats, effectiveRadarBaseline(tgtBase))
		ts.ampMAD = math.Round((feats[1]/1000.0)*100000) / 100000
		ts.phaseMAD = math.Round(feats[2]*100) / 100
		ts.score = tScore
		if tScore >= cfg.MotionThresh {
			ts.state = "motion"
		} else if tScore >= cfg.MicroThresh {
			ts.state = "micro"
		} else {
			ts.state = "empty"
		}

		// Per-target empty-room calibration collection
		if re.calActive && (re.calTargetMAC == "" || re.calTargetMAC == pktMAC) {
			ts.calFeats = append(ts.calFeats, feats)
		}
		if re.calActive && time.Since(re.calStart) >= re.calDur {
			updates := make(map[string]RadarBaseline)
			var worstP99, worstMax, sumP50 float64
			nDone := 0
			totalCalFrames := 0
			for _, tc := range cfg.Targets {
				if re.calTargetMAC != "" && tc.MAC != re.calTargetMAC {
					continue
				}
				st := re.targets[tc.MAC]
				if st == nil || len(st.calFeats) < 15 {
					continue
				}
				nb, scs := computeBaselineFromFeats(st.calFeats, st.chanspec)
				updates[tc.MAC] = nb
				totalCalFrames += len(st.calFeats)
				sumP50 += pctFloat64(scs, 50)
				if p99 := pctFloat64(scs, 99); p99 > worstP99 {
					worstP99 = p99
				}
				if mx := pctFloat64(scs, 100); mx > worstMax {
					worstMax = mx
				}
				nDone++
			}
			if nDone > 0 {
				re.calActive = false
				for _, st := range re.targets {
					st.calFeats = nil
				}
				calDone = true
				calDoneUpdates = updates
				avgP50 := sumP50 / float64(nDone)
				micro := math.Round(math.Max(math.Max(worstP99*1.45, worstMax*1.3), 3.5)*10) / 10
				motion := math.Round(math.Max(micro*2.5, 12.0)*10) / 10
				if re.calTargetMAC == "" || len(cfg.Targets) <= 1 {
					calUpdateThresholds = true
					calDoneMicro = micro
					calDoneMotion = motion
					re.calLastMsg = fmt.Sprintf("标定完成（%d 台设备共 %d 帧，独立 6 通道基线已更新）：空房中位 %.2f / P99 %.2f / 峰值 %.2f → 微动 %.1f / 有人 %.1f",
						nDone, totalCalFrames, avgP50, worstP99, worstMax, micro, motion)
				} else {
					re.calLastMsg = fmt.Sprintf("单设备标定完成（%s，%d 帧）：独立基线已更新（空房峰值 %.2f，保留全局阈值）",
						re.calTargetMAC, totalCalFrames, worstMax)
				}
				re.calTargetMAC = ""
			}
		}

		// Fuse all fresh active targets into room-level score & metrics.
		activeScores := make([]float64, 0, len(cfg.Targets)+1)
		var lead *radarTargetState
		if len(cfg.Targets) > 0 {
			for _, tc := range cfg.Targets {
				st := re.targets[tc.MAC]
				if st == nil || st.ringLen < winLen || st.lastFrameAt.IsZero() || fr.ts.Sub(st.lastFrameAt) > radarFreshWindow {
					continue
				}
				activeScores = append(activeScores, st.score)
				if lead == nil || st.score > lead.score {
					lead = st
				}
			}
		}
		if len(activeScores) == 0 {
			activeScores = append(activeScores, ts.score)
			lead = ts
		}
		away := homeMask == 0
		bypassThresh := cfg.MotionThresh * 2.0
		if away {
			bypassThresh = cfg.MotionThresh * 4.0
		}
		entryScore, holdScore := fuseRadarScoresWithBypass(activeScores, cfg.FusionMode, cfg.MotionThresh, bypassThresh)
		re.score = entryScore
		re.ampMAD = lead.ampMAD
		re.phaseMAD = lead.phaseMAD
		re.rssi0 = lead.rssi0
		re.rssi1 = lead.rssi1
		re.chanspec = lead.chanspec

		stStr := "empty"
		if entryScore >= cfg.MotionThresh {
			stStr = "motion"
		} else if entryScore >= cfg.MicroThresh || (!away && re.occupied && holdScore >= cfg.MicroThresh) {
			stStr = "micro"
		}
		re.state = stStr

		if re.occupied {
			re.lastOccupiedAt = fr.ts
		}
		if changed, fromS, toS, detail, peak := re.evalPresenceFSMDualWithAway(entryScore, holdScore, cfg, fr.ts, away); changed {
			radarChanged = true
			if re.occupied {
				re.lastOccupiedAt = fr.ts
			}
			// Suppress noisy midnight occupied<->empty rollover spam while sleeping;
			// sleep onset/wakeup transitions are logged cleanly at minute boundaries.
			if !re.sleeping {
				re.events = append(re.events, RadarEvent{
					Ts:        fr.ts.Unix(),
					From:      fromS,
					To:        toS,
					PeakScore: math.Round(peak*100) / 100,
					Detail:    detail,
				})
				if len(re.events) > radarEventsMax {
					re.events = append([]RadarEvent(nil), re.events[len(re.events)-radarEventsMax:]...)
				}
			}
			if strings.HasPrefix(cfg.WebhookURL, "http://") || strings.HasPrefix(cfg.WebhookURL, "https://") {
				webhookPayload = map[string]any{
					"event":          "csi_presence",
					"state":          toS,
					"score":          entryScore,
					"peak_score":     math.Round(peak*100) / 100,
					"iface":          lead.bss,
					"target_mac":     lead.mac,
					"active_targets": len(activeScores),
					"fusion_mode":    cfg.FusionMode,
					"ts":             fr.ts.Unix(),
				}
			}
		}

		// 1-second live bucket
		secTs := fr.ts.Unix()
		if re.secBucketTs == 0 {
			re.secBucketTs = secTs
			re.secPeak = entryScore
			re.secAmp = re.ampMAD
			re.secPhase = re.phaseMAD
			re.secState = re.state
			re.secOcc = re.occupied
		} else if secTs != re.secBucketTs {
			re.livePoints = append(re.livePoints, RadarPoint{
				Ts:       re.secBucketTs,
				Score:    re.secPeak,
				AmpMAD:   re.secAmp,
				PhaseMAD: re.secPhase,
				State:    re.secState,
				Occupied: re.secOcc,
			})
			if len(re.livePoints) > radarLiveMax {
				re.livePoints = append([]RadarPoint(nil), re.livePoints[len(re.livePoints)-radarLiveMax:]...)
			}
			minTs := (re.secBucketTs / 60) * 60
			if re.minBucketTs == 0 {
				re.minBucketTs = minTs
			}
			if minTs != re.minBucketTs {
				meanScore := 0.0
				if re.minCnt > 0 {
					meanScore = math.Round((re.minSum/float64(re.minCnt))*100) / 100
				}
				re.histPoints = append(re.histPoints, RadarMinute{
					Ts:        re.minBucketTs,
					PeakScore: re.minPeak,
					OccSec:    re.minOccSec,
					MeanScore: meanScore,
					MicroSec:  re.minMicroSec,
					ActiveSec: re.minActiveSec,
					HomeMask:  re.minHomeMask,
				})
				if len(re.histPoints) > radarHistMax {
					re.histPoints = append([]RadarMinute(nil), re.histPoints[len(re.histPoints)-radarHistMax:]...)
				}
				// Evaluate night sleep state transition once per minute to emit clean
				// "occupied -> sleeping" and "sleeping -> occupied/empty" events.
				// Only allow entering "sleeping" if the room was recently occupied (guards empty room).
				if len(re.histPoints) >= 30 {
					ss := analyzeSleep(re.histPoints, cfg, fr.ts, sleepLocation())
					if !re.sleeping {
						if ss.Available && ss.StillSleeping && homeMask != 0 &&
							(ss.DeepMin >= 10 || !re.occupied) && ss.TurnsPerHr <= 8.0 &&
							!re.lastOccupiedAt.IsZero() && fr.ts.Sub(re.lastOccupiedAt) <= 45*time.Minute {
							re.sleeping = true
							re.events = append(re.events, RadarEvent{
								Ts:        fr.ts.Unix(),
								From:      "occupied",
								To:        "sleeping",
								PeakScore: math.Round(entryScore*100) / 100,
								Detail:    fmt.Sprintf("已进入安稳睡眠（入睡 %s，夜间翻身记录已静默）", ss.Onset),
							})
							if len(re.events) > radarEventsMax {
								re.events = append([]RadarEvent(nil), re.events[len(re.events)-radarEventsMax:]...)
							}
						}
					} else if !ss.Available || !ss.StillSleeping || homeMask == 0 {
						re.sleeping = false
						toState := "occupied"
						detail := fmt.Sprintf("已起床封存（起床 %s，时长 %.2fh，评分 %d）", ss.Wakeup, ss.TSTHours, ss.Score)
						if homeMask == 0 {
							toState = "empty"
							detail = "检测到离家，结束睡眠状态"
						}
						re.events = append(re.events, RadarEvent{
							Ts:        fr.ts.Unix(),
							From:      "sleeping",
							To:        toState,
							PeakScore: math.Round(entryScore*100) / 100,
							Detail:    detail,
						})
						if len(re.events) > radarEventsMax {
							re.events = append([]RadarEvent(nil), re.events[len(re.events)-radarEventsMax:]...)
						}
					}
				}
				re.minBucketTs = minTs
				re.minPeak = 0
				re.minOccSec = 0
				re.minSum = 0
				re.minCnt = 0
				re.minMicroSec = 0
				re.minActiveSec = 0
				re.minHomeMask = 0
			}
			if re.secPeak > re.minPeak {
				re.minPeak = re.secPeak
			}
			if re.secOcc {
				re.minOccSec++
			}
			re.minSum += re.secPeak
			re.minCnt++
			if re.secPeak >= cfg.MicroThresh {
				re.minMicroSec++
			}
			if re.secPeak >= cfg.MotionThresh {
				re.minActiveSec++
			}
			re.minHomeMask |= homeMask
			re.secBucketTs = secTs
			re.secPeak = entryScore
			re.secAmp = re.ampMAD
			re.secPhase = re.phaseMAD
			re.secState = re.state
			re.secOcc = re.occupied
		} else {
			if entryScore > re.secPeak {
				re.secPeak = entryScore
				re.secAmp = re.ampMAD
				re.secPhase = re.phaseMAD
				re.secState = re.state
			}
			if re.occupied {
				re.secOcc = true
			}
		}
	}
	if len(re.rawSubs) > 0 {
		rec := radarRawRecord{
			TsMs:     fr.ts.UnixMilli(),
			Radio:    radio,
			MAC:      pktMAC,
			RSSI0:    r0,
			RSSI1:    r1,
			Chanspec: chanspec,
			Score:    ts.score,
			Occupied: re.occupied,
			IQ:       rawIQ,
		}
		for ch, filterMAC := range re.rawSubs {
			if filterMAC != "" && filterMAC != pktMAC {
				continue
			}
			select {
			case ch <- rec:
			default:
			}
		}
	}
	re.mu.Unlock()

	if calDone {
		_ = s.updateConfig(func(c *PanelConfig) {
			c.Radar = normalizeRadarConfig(c.Radar)
			for i := range c.Radar.Targets {
				if nb, ok := calDoneUpdates[c.Radar.Targets[i].MAC]; ok {
					b := nb
					c.Radar.Targets[i].Baseline = &b
				}
			}
			if calUpdateThresholds {
				c.Radar.MicroThresh = calDoneMicro
				c.Radar.MotionThresh = calDoneMotion
			}
			c.Radar = normalizeRadarConfig(c.Radar)
		})
	}
	if radarChanged {
		s.notifyMQTTRadarEvent()
	}
	if webhookPayload != nil && cfg.WebhookURL != "" {
		go postRadarWebhook(cfg.WebhookURL, webhookPayload)
	}
}

func postRadarWebhook(url string, payload map[string]any) {
	b, err := json.Marshal(payload)
	if err != nil {
		return
	}
	cli := &http.Client{Timeout: 5 * time.Second}
	resp, err := cli.Post(url, "application/json", bytes.NewReader(b))
	if err == nil && resp != nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}
}

func (s *Server) listRadarCandidates() []RadarCandidate {
	var out []RadarCandidate
	seen := make(map[string]bool)
	for _, bss := range s.allWirelessIfaces() {
		radio := radarParentRadio(bss)
		band := "2.4G"
		if radio == "wl1" {
			band = "5G"
		}
		isGuest := strings.Contains(bss, ".")
		raw := runCmd(2*time.Second, "wl", "-i", bss, "assoclist")
		for _, line := range strings.Split(raw, "\n") {
			f := strings.Fields(line)
			if len(f) >= 2 && reMAC.MatchString(f[1]) {
				mac := strings.ToUpper(f[1])
				if seen[mac] {
					continue
				}
				seen[mac] = true
				rssi := 0
				if rStr := strings.TrimSpace(runCmd(1*time.Second, "wl", "-i", bss, "rssi", mac)); rStr != "" {
					if v, err := strconv.Atoi(strings.Fields(rStr)[0]); err == nil {
						rssi = v
					}
				}
				out = append(out, RadarCandidate{
					Iface:   bss,
					Radio:   radio,
					Band:    band,
					IsGuest: isGuest,
					MAC:     mac,
					Note:    s.displayName(mac),
					RSSI:    rssi,
				})
			}
		}
	}
	return out
}

func (s *Server) snapshotRadarTargetsLocked(cfg RadarConfig, now time.Time) (list []RadarTargetStatus, activeCount int, anyStale bool) {
	re := s.radar
	list = make([]RadarTargetStatus, 0, len(cfg.Targets))
	for _, tc := range cfg.Targets {
		st := re.targets[tc.MAC]
		lbl := tc.Label
		if lbl == "" {
			lbl = s.displayName(tc.MAC)
		}
		item := RadarTargetStatus{
			MAC:          tc.MAC,
			Label:        lbl,
			Iface:        tc.Iface,
			State:        "waiting",
			LastFrameSec: -1,
			Calibrated:   tc.Baseline != nil,
		}
		if tc.Baseline != nil {
			item.BaselineChanspec = tc.Baseline.Chanspec
		}
		if st != nil {
			item.Radio = st.radio
			item.BSS = st.bss
			item.Online = st.online
			item.Armed = st.armed
			item.Frames = st.frames
			item.RSSI0 = st.rssi0
			item.RSSI1 = st.rssi1
			item.Score = st.score
			item.AmpMAD = st.ampMAD
			item.PhaseMAD = st.phaseMAD
			if st.chanspec != 0 {
				item.Chanspec = fmt.Sprintf("0x%04x", st.chanspec)
			}
			if !st.lastFrameAt.IsZero() {
				item.LastFrameSec = int(now.Sub(st.lastFrameAt).Seconds())
			}
			fresh := st.online && st.armed && !st.lastFrameAt.IsZero() && now.Sub(st.lastFrameAt) <= radarFreshWindow
			if fresh {
				item.State = st.state
				activeCount++
			} else if st.armed {
				item.State = "waiting"
			} else {
				item.State = "offline"
			}
			if tc.Baseline != nil && tc.Baseline.Chanspec != "" && st.chanspec != 0 && tc.Baseline.Chanspec != item.Chanspec {
				item.BaselineStale = true
				anyStale = true
			}
		}
		list = append(list, item)
	}
	return list, activeCount, anyStale
}

func (s *Server) handleRadar(w http.ResponseWriter, r *http.Request) {
	cfg := normalizeRadarConfig(s.getConfig().Radar)
	re := s.radar

	proto0 := s.detectCSIMONProto("wl0")
	proto1 := s.detectCSIMONProto("wl1")
	proto := proto0
	if cfg.Iface == "wl1" && proto1 > 0 {
		proto = proto1
	}

	now := time.Now()
	re.mu.Lock()
	live := make([]RadarPoint, len(re.livePoints))
	copy(live, re.livePoints)
	hist := make([]RadarMinute, len(re.histPoints))
	copy(hist, re.histPoints)
	events := make([]RadarEvent, len(re.events))
	copy(events, re.events)
	calActive := re.calActive
	calPct := 0
	if calActive && re.calDur > 0 {
		calPct = int(math.Min(100, (time.Since(re.calStart).Seconds()/re.calDur.Seconds())*100))
	}
	curChanspec := fmt.Sprintf("0x%04x", re.chanspec)
	targetList, activeTargets, anyStale := s.snapshotRadarTargetsLocked(cfg, now)
	baselineStale := anyStale || (cfg.Baseline != nil && cfg.Baseline.Chanspec != "" && re.chanspec != 0 && cfg.Baseline.Chanspec != curChanspec)

	// Aggregate radio fault messages if any
	faultMsg := re.faultMsg
	if faultMsg == "" {
		var fm []string
		for _, radio := range []string{"wl0", "wl1"} {
			if rs := re.radios[radio]; rs != nil && rs.faultMsg != "" {
				fm = append(fm, rs.faultMsg)
			}
		}
		faultMsg = strings.Join(fm, "；")
	}

	snap := map[string]any{
		"supported":      proto0 > 0 || proto1 > 0,
		"proto_wl0":      proto0,
		"proto_wl1":      proto1,
		"netlink_proto":  proto,
		"config":         cfg,
		"targets":        targetList,
		"active_targets": activeTargets,
		"total_targets":  len(cfg.Targets),
		"fusion_mode":    cfg.FusionMode,
		"state":          re.state,
		"occupied":       re.occupied,
		"score":          re.score,
		"amp_mad":        re.ampMAD,
		"phase_mad":      re.phaseMAD,
		"rssi0":          re.rssi0,
		"rssi1":          re.rssi1,
		"chanspec":       curChanspec,
		"baseline_stale": baselineStale,
		"frames":         re.frames,
		"last_frame_sec": int(time.Since(re.lastFrameAt).Seconds()),
		"live_points":    live,
		"hist_points":    hist,
		"events":         events,
		"calibrating":    calActive,
		"cal_progress":   calPct,
		"cal_message":    re.calLastMsg,
		"fault_message":  faultMsg,
	}
	if re.lastFrameAt.IsZero() {
		snap["last_frame_sec"] = -1
	}
	re.mu.Unlock()

	snap["candidates"] = s.listRadarCandidates()
	writeJSON(w, r, http.StatusOK, snap)
}

func (s *Server) handleRadarConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, r, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req RadarConfig
	if err := json.NewDecoder(io.LimitReader(r.Body, 16384)).Decode(&req); err != nil {
		writeErr(w, r, http.StatusBadRequest, "请求格式错误")
		return
	}
	req.WebhookURL = strings.TrimSpace(req.WebhookURL)
	if req.WebhookURL != "" && !strings.HasPrefix(req.WebhookURL, "http://") && !strings.HasPrefix(req.WebhookURL, "https://") {
		writeErr(w, r, http.StatusBadRequest, "Webhook 仅支持 http:// 或 https://")
		return
	}
	if len(req.Targets) > radarMaxTargets {
		writeErr(w, r, http.StatusBadRequest, fmt.Sprintf("最多支持同时监测 %d 台 CSI 设备", radarMaxTargets))
		return
	}

	req = normalizeRadarConfig(req)
	if req.Enabled && len(req.Targets) == 0 {
		writeErr(w, r, http.StatusBadRequest, "开启雷达前请至少添加 1 台有效的目标终端 MAC")
		return
	}

	var saved RadarConfig
	if err := s.updateConfig(func(c *PanelConfig) {
		prev := normalizeRadarConfig(c.Radar)
		prevBases := make(map[string]*RadarBaseline, len(prev.Targets))
		for _, pt := range prev.Targets {
			if pt.Baseline != nil {
				b := *pt.Baseline
				prevBases[pt.MAC] = &b
			}
		}
		for i := range req.Targets {
			if req.Targets[i].Baseline == nil {
				if pb, ok := prevBases[req.Targets[i].MAC]; ok {
					b := *pb
					req.Targets[i].Baseline = &b
				}
			}
		}
		saved = normalizeRadarConfig(req)
		c.Radar = saved
	}); err != nil {
		writeErr(w, r, http.StatusInternalServerError, err.Error())
		return
	}

	s.radar.mu.Lock()
	s.radar.faultMsg = ""
	for _, rs := range s.radar.radios {
		rs.faultMsg = ""
	}
	s.radar.mu.Unlock()
	s.radar.notifyReload()
	s.notifyMQTTPush()
	writeJSON(w, r, http.StatusOK, map[string]any{"ok": true, "config": saved})
}

func (s *Server) handleRadarCalibrate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, r, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	cfg := normalizeRadarConfig(s.getConfig().Radar)
	if !cfg.Enabled || len(cfg.Targets) == 0 {
		writeErr(w, r, http.StatusBadRequest, "请先启用雷达并添加在线目标终端，再执行空房标定")
		return
	}
	var req struct {
		DurationSec int    `json:"duration_sec"`
		TargetMAC   string `json:"target_mac"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 1024)).Decode(&req)
	dur := req.DurationSec
	if dur < 10 || dur > 120 {
		dur = 30
	}
	targetMAC := strings.ToUpper(strings.TrimSpace(req.TargetMAC))
	if targetMAC != "" && findTargetInConfig(cfg, targetMAC) == nil {
		writeErr(w, r, http.StatusBadRequest, "指定标定的 MAC 不在当前监测列表中")
		return
	}

	s.radar.mu.Lock()
	if s.radar.calActive {
		s.radar.mu.Unlock()
		writeErr(w, r, http.StatusConflict, "标定已在进行中")
		return
	}
	s.radar.calActive = true
	s.radar.calStart = time.Now()
	s.radar.calDur = time.Duration(dur) * time.Second
	s.radar.calTargetMAC = targetMAC
	for _, st := range s.radar.targets {
		st.calFeats = nil
	}
	if targetMAC != "" {
		s.radar.calLastMsg = fmt.Sprintf("正在对 %s 进行 %d 秒空房底噪标定，请保持房间静止…", targetMAC, dur)
	} else {
		s.radar.calLastMsg = fmt.Sprintf("正在对全部在线目标进行 %d 秒空房底噪标定，请保持房间静止…", dur)
	}
	s.radar.mu.Unlock()
	writeJSON(w, r, http.StatusOK, map[string]any{"ok": true, "duration_sec": dur, "target_mac": targetMAC})
}

func (s *Server) handleRadarTestWebhook(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, r, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		URL string `json:"url"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 2048)).Decode(&req)
	url := strings.TrimSpace(req.URL)
	if url == "" {
		url = s.getConfig().Radar.WebhookURL
	}
	if !strings.HasPrefix(url, "http://") && !strings.HasPrefix(url, "https://") {
		writeErr(w, r, http.StatusBadRequest, "请先填写有效的 http:// 或 https:// Webhook 地址")
		return
	}
	cfg := normalizeRadarConfig(s.getConfig().Radar)
	s.radar.mu.Lock()
	curScore := s.radar.score
	s.radar.mu.Unlock()
	payload := map[string]any{
		"event":        "csi_presence_test",
		"state":        "test",
		"score":        curScore,
		"iface":        cfg.Iface,
		"target_mac":   cfg.TargetMAC,
		"total_targets": len(cfg.Targets),
		"fusion_mode":  cfg.FusionMode,
		"ts":           time.Now().Unix(),
	}
	b, _ := json.Marshal(payload)
	t0 := time.Now()
	cli := &http.Client{Timeout: 6 * time.Second}
	resp, err := cli.Post(url, "application/json", bytes.NewReader(b))
	if err != nil {
		writeErr(w, r, http.StatusBadGateway, fmt.Sprintf("推送失败: %v", err))
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
	writeJSON(w, r, http.StatusOK, map[string]any{
		"ok":          resp.StatusCode >= 200 && resp.StatusCode < 300,
		"status_code": resp.StatusCode,
		"elapsed_ms":  time.Since(t0).Milliseconds(),
		"message":     fmt.Sprintf("HTTP %d（耗时 %dms）", resp.StatusCode, time.Since(t0).Milliseconds()),
	})
}

// handleRadarRaw streams live raw 14-subcarrier dual-antenna CSI frames as NDJSON
// (zero flash writes, zero impact on radar ingestion when no client is attached).
// Optional query parameters: ?sec=180&mac=AA:BB:CC:DD:EE:FF
func (s *Server) handleRadarRaw(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, r, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var dur time.Duration
	if secStr := strings.TrimSpace(r.URL.Query().Get("sec")); secStr != "" {
		sec, err := strconv.Atoi(secStr)
		if err != nil || sec < 0 {
			writeErr(w, r, http.StatusBadRequest, "无效的 sec 参数")
			return
		}
		if sec > 43200 {
			sec = 43200
		}
		dur = time.Duration(sec) * time.Second
	}
	filterMAC := strings.ToUpper(strings.TrimSpace(r.URL.Query().Get("mac")))
	if filterMAC != "" && !reMAC.MatchString(filterMAC) {
		writeErr(w, r, http.StatusBadRequest, "无效的 mac 参数")
		return
	}

	re := s.radar
	ch := make(chan radarRawRecord, 64)
	re.mu.Lock()
	if re.rawSubs == nil {
		re.rawSubs = make(map[chan radarRawRecord]string)
	}
	if len(re.rawSubs) >= radarMaxRawSubs {
		re.mu.Unlock()
		writeErr(w, r, http.StatusTooManyRequests, "原始 CSI 订阅连接数已达上限")
		return
	}
	re.rawSubs[ch] = filterMAC
	re.mu.Unlock()
	defer func() {
		re.mu.Lock()
		delete(re.rawSubs, ch)
		re.mu.Unlock()
	}()

	setSecurityHeaders(w, false)
	w.Header().Set("Content-Type", "application/x-ndjson; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	if flusher != nil {
		flusher.Flush()
	}

	var deadline <-chan time.Time
	if dur > 0 {
		timer := time.NewTimer(dur)
		defer timer.Stop()
		deadline = timer.C
	}

	ctx := r.Context()
	for {
		select {
		case <-ctx.Done():
			return
		case <-deadline:
			return
		case rec := <-ch:
			b, err := json.Marshal(rec)
			if err != nil {
				continue
			}
			b = append(b, '\n')
			if _, err := w.Write(b); err != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
	}
}

var errRadarReload = errors.New("radar reload requested")
