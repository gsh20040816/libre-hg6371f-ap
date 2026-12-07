//go:build linux

package main

import (
	"fmt"
	"log"
	"strings"
	"syscall"
	"time"
)

func (s *Server) startCSIRadar() {
	// Wait only for startup RF parameter application to finish (zero arbitrary boot sleep).
	<-s.startupDone

	// Run independent per-radio CSIMON workers so wl0 (wl0 + wl0.1, Netlink 28)
	// and wl1 (wl1 + wl1.1, Netlink 23) can monitor multiple devices simultaneously.
	go s.runRadioRadarLoop("wl0")
	go s.runRadioRadarLoop("wl1")

	// Housekeeping ticker: keep overall state and occupancy expiry accurate when targets are offline.
	tk := time.NewTicker(2 * time.Second)
	defer tk.Stop()
	for range tk.C {
		cfg := normalizeRadarConfig(s.getConfig().Radar)
		re := s.radar
		now := time.Now()
		var wh map[string]any
		expired := false

		re.mu.Lock()
		if !cfg.Enabled || len(cfg.Targets) == 0 {
			re.state = "empty"
			re.occupied = false
			re.lastEmptyAt = time.Time{}
			re.score = 0
			re.mu.Unlock()
			continue
		}
		anyArmed := false
		anyFresh := false
		for _, tc := range cfg.Targets {
			st := re.targets[tc.MAC]
			if st == nil {
				continue
			}
			if st.armed {
				anyArmed = true
			}
			if st.online && st.armed && !st.lastFrameAt.IsZero() && now.Sub(st.lastFrameAt) <= radarFreshWindow {
				anyFresh = true
			}
		}
		if !anyFresh {
			wasOcc := re.occupied
			reason := "目标终端离线"
			if re.suspendCount["wl0"] > 0 || re.suspendCount["wl1"] > 0 {
				reason = "射频重载暂停"
			}
			wh = re.expireOccupiedIfDueLocked(cfg, now, reason)
			expired = wasOcc && !re.occupied
			if !anyArmed {
				// Check if all active radios had a DMA fault
				if re.faultMsg != "" {
					re.state = "dma_fault"
				} else {
					re.state = "waiting"
				}
			}
		}
		re.mu.Unlock()

		if expired {
			s.notifyMQTTRadarEvent()
		}
		if wh != nil && cfg.WebhookURL != "" {
			go postRadarWebhook(cfg.WebhookURL, wh)
		}
	}
}

func (s *Server) runRadioRadarLoop(radio string) {
	rs := s.radar.radios[radio]
	wasWaiting := false

	for {
		cfg := normalizeRadarConfig(s.getConfig().Radar)
		if !cfg.Enabled || len(cfg.Targets) == 0 {
			wasWaiting = false
			s.clearRadioTargets(radio)
			select {
			case <-rs.reloadCh:
			case <-time.After(10 * time.Second):
			}
			continue
		}

		// Never arm CSIMON while this radio is suspended for hostapd restart / power-off / shutdown.
		if s.radar.isSuspended(radio) {
			wasWaiting = true
			s.clearRadioTargets(radio)
			select {
			case <-rs.reloadCh:
			case <-time.After(2 * time.Second):
			}
			continue
		}

		proto := s.detectCSIMONProto(radio)
		if proto <= 0 {
			select {
			case <-rs.reloadCh:
			case <-time.After(30 * time.Second):
			}
			continue
		}

		// CRITICAL: Never arm Broadcom CSIMON for an unassociated STA — wl.ko can hang
		// if csimon is enabled while target MAC is absent from assoclist.
		assoc := s.assocMapForRadio(radio)
		wantMACs, bssByMAC := matchTargetsOnRadio(cfg, radio, assoc)
		if len(wantMACs) == 0 {
			wasWaiting = true
			s.clearRadioTargets(radio)
			select {
			case <-rs.reloadCh:
			case <-time.After(5 * time.Second):
			}
			continue
		}

		// Brief settle after a fresh association or radio reload so WPA 4-way handshake completes cleanly.
		if wasWaiting {
			wasWaiting = false
			time.Sleep(2 * time.Second)
			if s.radar.isSuspended(radio) {
				wasWaiting = true
				continue
			}
			assoc = s.assocMapForRadio(radio)
			wantMACs, bssByMAC = matchTargetsOnRadio(cfg, radio, assoc)
			if len(wantMACs) == 0 {
				wasWaiting = true
				continue
			}
		}

		if dmaFault := s.runRadioRadarSession(radio, cfg, proto, wantMACs, bssByMAC); dmaFault {
			// Back off instead of repeatedly hammering armCSIMON on a wedged M2M DMA core.
			select {
			case <-rs.reloadCh:
			case <-time.After(60 * time.Second):
			}
		}
	}
}

func (s *Server) clearRadioTargets(radio string) {
	re := s.radar
	rs := re.radios[radio]
	re.mu.Lock()
	var prevArmed []string
	for m := range rs.armedMACs {
		prevArmed = append(prevArmed, m)
	}
	rs.armedMACs = make(map[string]bool)
	for _, ts := range re.targets {
		if ts.radio == radio {
			ts.armed = false
			ts.online = false
			ts.state = "waiting"
		}
	}
	re.mu.Unlock()
	if len(prevArmed) > 0 || s.isCSIMONActive(radio) {
		s.disarmRadioCSIMON(radio, prevArmed)
	}
}

func (s *Server) runRadioRadarSession(radio string, cfg RadarConfig, proto int, wantMACs []string, bssByMAC map[string]string) bool {
	// Always set SOCK_CLOEXEC so background daemons spawned via rc-service/hostapd
	// never inherit the Netlink fd across reloads.
	fd, err := syscall.Socket(syscall.AF_NETLINK, syscall.SOCK_RAW|syscall.SOCK_CLOEXEC, proto)
	if err != nil {
		log.Printf("csi-radar: %s netlink socket proto=%d failed: %v", radio, proto, err)
		time.Sleep(10 * time.Second)
		return false
	}
	syscall.CloseOnExec(fd)
	defer syscall.Close(fd)

	_ = syscall.SetsockoptInt(fd, syscall.SOL_SOCKET, syscall.SO_RCVBUF, 512*1024)
	// Pid: 0 lets the kernel auto-allocate a unique, unused Netlink port ID every time.
	sa := &syscall.SockaddrNetlink{
		Family: syscall.AF_NETLINK,
		Pid:    0,
		Groups: 0xff,
	}
	if err := syscall.Bind(fd, sa); err != nil {
		log.Printf("csi-radar: %s bind proto=%d failed: %v", radio, proto, err)
		time.Sleep(10 * time.Second)
		return false
	}
	tv := syscall.Timeval{Sec: 1, Usec: 0}
	_ = syscall.SetsockoptTimeval(fd, syscall.SOL_SOCKET, syscall.SO_RCVTIMEO, &tv)

	re := s.radar
	rs := re.radios[radio]
	doneCh := make(chan struct{})

	re.mu.Lock()
	if re.suspendCount[radio] > 0 {
		re.mu.Unlock()
		return false
	}
	rs.sessionDone = doneCh
	rs.netlinkProto = proto
	rs.faultMsg = ""
	rs.armedMACs = make(map[string]bool, len(wantMACs))
	for _, mac := range wantMACs {
		rs.armedMACs[mac] = true
		ts := re.getOrCreateTargetLocked(mac)
		ts.radio = radio
		ts.bss = bssByMAC[mac]
		ts.online = true
		ts.armed = true
		ts.ringLen = 0
		ts.ringIdx = 0
		ts.state = "empty"
	}
	if re.netlinkProto == 0 {
		re.netlinkProto = proto
	}
	re.faultMsg = ""
	re.mu.Unlock()

	defer func() {
		re.mu.Lock()
		if rs.sessionDone == doneCh {
			rs.sessionDone = nil
		}
		for _, mac := range wantMACs {
			delete(rs.armedMACs, mac)
			if ts := re.targets[mac]; ts != nil && ts.radio == radio {
				ts.armed = false
				ts.online = false
				ts.state = "waiting"
			}
		}
		re.mu.Unlock()
		close(doneCh)
	}()

	s.armRadioCSIMON(radio, wantMACs, cfg.IntervalMs)
	defer s.disarmRadioCSIMON(radio, wantMACs)

	var desc []string
	for _, mac := range wantMACs {
		desc = append(desc, fmt.Sprintf("%s@%s", mac, bssByMAC[mac]))
	}
	log.Printf("csi-radar: armed %s targets=[%s] interval=%dms proto=%d", radio, strings.Join(desc, ","), cfg.IntervalMs, proto)

	baseStats := s.readCSIMONStats(radio)
	buf := make([]byte, 8192)
	idleTicks := 0
	lastReconcile := time.Now()

	for {
		if re.isSuspended(radio) {
			return false
		}
		select {
		case <-rs.reloadCh:
			return false
		default:
		}

		// Periodically reconcile associated targets on this radio (handles joins/leaves on wl0/wl0.1/wl1/wl1.1).
		if time.Since(lastReconcile) >= 5*time.Second {
			lastReconcile = time.Now()
			curCfg := normalizeRadarConfig(s.getConfig().Radar)
			if !curCfg.Enabled || curCfg.IntervalMs != cfg.IntervalMs {
				return false
			}
			curAssoc := s.assocMapForRadio(radio)
			curWant, curBSS := matchTargetsOnRadio(curCfg, radio, curAssoc)
			if !sameStringSlice(curWant, wantMACs) {
				log.Printf("csi-radar: %s target set changed (%v -> %v), re-arming", radio, wantMACs, curWant)
				return false
			}
			re.mu.Lock()
			for mac, bss := range curBSS {
				if ts := re.targets[mac]; ts != nil {
					ts.bss = bss
				}
			}
			re.mu.Unlock()
		}

		n, _, err := syscall.Recvfrom(fd, buf, 0)
		if err != nil {
			if err == syscall.EAGAIN || err == syscall.EWOULDBLOCK || err == syscall.EINTR {
				if re.isSuspended(radio) {
					return false
				}
				idleTicks++
				if idleTicks >= 5 {
					curAssoc := s.assocMapForRadio(radio)
					curWant, _ := matchTargetsOnRadio(cfg, radio, curAssoc)
					if !sameStringSlice(curWant, wantMACs) {
						log.Printf("csi-radar: %s targets changed during idle (%v -> %v), disarming", radio, wantMACs, curWant)
						return false
					}
					curStats := s.readCSIMONStats(radio)
					var dDDR, dFail uint64
					if curStats.ddrCnt >= baseStats.ddrCnt {
						dDDR = curStats.ddrCnt - baseStats.ddrCnt
					}
					if curStats.ddrFailCnt >= baseStats.ddrFailCnt {
						dFail = curStats.ddrFailCnt - baseStats.ddrFailCnt
					}
					if dDDR == 0 && dFail >= 15 {
						msg := fmt.Sprintf("%s 硬件 M2M DMA 搬运失败（+%d 帧未写入 DDR），已自动撤防保护；请重启 AP 或切换另一频段", radio, dFail)
						log.Printf("csi-radar: %s M2M DMA stall detected (xfer_to_ddr=0, fail=+%d), disarming", radio, dFail)
						re.mu.Lock()
						rs.faultMsg = msg
						re.faultMsg = msg
						re.mu.Unlock()
						return true
					}
					if idleTicks >= 15 {
						idleTicks = 0
						s.armRadioCSIMON(radio, wantMACs, cfg.IntervalMs)
						baseStats = s.readCSIMONStats(radio)
					}
				}
				continue
			}
			log.Printf("csi-radar: %s recv error: %v", radio, err)
			time.Sleep(2 * time.Second)
			return false
		}
		idleTicks = 0
		if n > 16 {
			s.ingestCSIPayloadForRadio(radio, buf[16:n])
		}
	}
}
