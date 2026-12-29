package inputs

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/chungweeeei/SyncAI-Robot-Agent/internal/backend"
)

// RobotStateSource is the data source RobotState needs; *backend.Client implements it, and tests can swap in a fake.
type RobotStateSource interface {
	GetRobotState(ctx context.Context) (backend.RobotState, error)
}

// RobotStateConfig is the configuration of the robot_state sensor.
type RobotStateConfig struct {
	PollInterval time.Duration // poll interval
	StaleAfter   time.Duration // with no new data for longer than this, the snapshot is stale

	// WarmupSamples is how many consecutive samples with an advancing timestamp are needed before reporting starts.
	// It avoids two things: the robot_state node always reports mode AUTO right after it starts,
	// and the node having died long ago while the backend still returns the last cached one.
	WarmupSamples int

	MotorHotC int // a motor temperature >= this value counts as overheating. TODO: confirm the actual G23 threshold

	// BatteryThresholds are the levels that wake the agent when the battery crosses them downward, ordered high to low.
	BatteryThresholds []int
	// BatteryHysteresis: a threshold is re-armed only after the battery recovers above "notified threshold + this value".
	BatteryHysteresis int
	BatteryLowPct     int // battery level marked LOW in the text
	BatteryCritPct    int // battery level marked CRITICAL in the text
}

// DefaultRobotStateConfig returns the Phase 1 defaults (robot_state publishes at 1 Hz).
func DefaultRobotStateConfig() RobotStateConfig {
	return RobotStateConfig{
		PollInterval:      time.Second,
		StaleAfter:        5 * time.Second,
		WarmupSamples:     2,
		MotorHotC:         70,
		BatteryThresholds: []int{30, 20, 10},
		BatteryHysteresis: 5,
		BatteryLowPct:     20,
		BatteryCritPct:    10,
	}
}

// WithChargeAt sets the level the agent goes to charge at: marked LOW in the
// text, and the highest one that wakes the agent.
func (c RobotStateConfig) WithChargeAt(pct int) RobotStateConfig {
	c.BatteryLowPct = pct
	th := []int{pct}
	for _, t := range c.BatteryThresholds {
		if t < pct {
			th = append(th, t)
		}
	}
	c.BatteryThresholds = th
	return c
}

// The strings below match the values returned by the backend.
const (
	ModeAuto        = "AUTO"
	MotionEstop     = "ESTOP"
	MotionDamping   = "DAMPING"
	MotionUnknown   = "UNKNOWN"
	PolicyUnknown   = "UNKNOWN"
	policyDefault   = "PPO"
	movingThreshold = 0.05 // m/s; below this speed the text omits the speed

	// Only a human can clear these two states (POST /robot/state); the agent has no tool for it.
	StateError         = "ERROR"
	StateCharging      = "CHARGING"
	StateUninitialized = "UNINITIALIZED"
)

// Locked reports whether this state is waiting for a human to clear it, during which no task may be dispatched.
func Locked(state string) bool { return state == StateError || state == StateUninitialized }

// RobotStatus is the typed state guards use to make decisions; the LLM sees the text produced by formatRobot.
type RobotStatus struct {
	SourceTS    int64 // the payload's timestamp (seconds)
	RobotID     string
	State       string // ERROR / UNINITIALIZED / RUNNING / CHARGING / WARNING / IDLE
	StateMsg    string // reason for ERROR, UNINITIALIZED
	Mode        string // MAINTENANCE / MANUAL / AUTO / UNKNOWN
	Motion      string // forced to UNKNOWN when the driver does not report
	Policy      string // forced to UNKNOWN when the driver does not report
	PoseValid   bool
	X, Y        float64
	YawDeg      float64
	Velocity    float64
	Map         string
	Battery     int
	RSSI        int
	MotorCount  int
	MotorsSeen  bool     // false = no motor data at all, driver_manager may not be running
	MotorFaults []string // joints with error != 0
	HotMotors   []string // joints with temperature >= MotorHotC
}

// RobotState is the "robot_state" sensor: it polls the backend's /api/v1/robot/state.
type RobotState struct {
	Latest

	cfg RobotStateConfig
	src RobotStateSource

	// The fields below are read and written only in Run's goroutine, so no lock is needed.
	lastTS      int64        // last seen payload timestamp
	haveTS      bool         // whether any payload has been seen
	lastFreshAt time.Time    // local time when the timestamp last advanced
	warm        int          // number of fresh samples received during warmup
	prev        *RobotStatus // last reported state; nil means never online yet
	stale       bool         // whether the stale wake has already been sent
	battNotify  int          // lowest battery threshold already notified; 0 means none

	// State read by guards: written by Run, read by other goroutines.
	curMu sync.RWMutex
	cur   RobotStatus
	curOK bool
}

// NewRobotState creates the robot_state sensor.
func NewRobotState(src RobotStateSource, cfg RobotStateConfig) *RobotState {
	return &RobotState{
		Latest: Latest{StaleAfter: cfg.StaleAfter},
		cfg:    cfg,
		src:    src,
	}
}

// Name implements Sensor.
func (s *RobotState) Name() string { return "robot_state" }

// Current returns the latest state for guards. ok is false if warmup is not complete or the data is stale;
// a guard should treat ok == false as "block all action tasks".
func (s *RobotState) Current() (st RobotStatus, ok bool) {
	s.curMu.RLock()
	st, ok = s.cur, s.curOK
	s.curMu.RUnlock()
	if !ok || s.Snapshot().Stale(time.Now()) {
		return RobotStatus{}, false
	}
	return st, true
}

// Run implements Sensor. HTTP errors do not end Run; they only let the data go stale.
func (s *RobotState) Run(ctx context.Context, wake WakeFunc) error {
	ticker := time.NewTicker(s.cfg.PollInterval)
	defer ticker.Stop()

	for {
		s.poll(ctx, wake)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// poll performs one poll.
func (s *RobotState) poll(ctx context.Context, wake WakeFunc) {
	now := time.Now()
	dto, err := s.src.GetRobotState(ctx)
	fresh := err == nil && (!s.haveTS || dto.Timestamp != s.lastTS) // != rather than >, so a clock set backwards does not get stuck

	if !fresh {
		// Request failed, 404, or timestamp did not advance: do not call Set, let the data go stale.
		// Wake once at the moment it goes stale, so the agent learns right away that the source is gone.
		if s.prev != nil && !s.stale && s.Snapshot().Stale(now) {
			s.stale = true
			wake("robot_state:stale")
		}
		return
	}

	// Too long between two fresh samples (first start, reconnect, node restart): warm up again.
	if !s.lastFreshAt.IsZero() && now.Sub(s.lastFreshAt) > s.cfg.StaleAfter {
		s.warm = 0
	}
	s.lastTS, s.haveTS, s.lastFreshAt = dto.Timestamp, true, now
	if s.warm < s.cfg.WarmupSamples {
		s.warm++
		if s.warm < s.cfg.WarmupSamples {
			return
		}
	}

	cur := fromDTO(dto, s.cfg)
	s.Set(formatRobot(cur, s.cfg))
	s.curMu.Lock()
	s.cur, s.curOK = cur, true
	s.curMu.Unlock()

	switch {
	case s.prev == nil:
		// First time online: no transition comparison, the state is all in Text; battery thresholds start from the current level with no extra wake.
		s.battNotify = BatteryLevel(cur.Battery, s.cfg.BatteryThresholds)
		wake("robot_state:online")
	case s.stale:
		// Reconnected: do not wake for each difference across the outage, send a single recovered.
		s.battNotify = BatteryLevel(cur.Battery, s.cfg.BatteryThresholds)
		s.stale = false
		wake("robot_state:recovered")
	default:
		var reasons []string
		reasons, s.battNotify = transitions(*s.prev, cur, s.battNotify, s.cfg)
		for _, r := range reasons {
			wake("robot_state:" + r)
		}
	}
	s.prev = &cur
}

// fromDTO converts the backend's JSON into the typed state.
func fromDTO(d backend.RobotState, cfg RobotStateConfig) RobotStatus {
	st := RobotStatus{
		SourceTS:   d.Timestamp,
		RobotID:    d.RobotID,
		State:      d.State,
		StateMsg:   d.StateMessage,
		Mode:       d.Mode,
		Motion:     d.LowLevelMode.Motion,
		Policy:     d.LowLevelMode.Policy,
		PoseValid:  d.LocalizationValid,
		Map:        d.Map,
		Battery:    d.BatteryStatus.BatteryPercentage,
		RSSI:       d.NetworkStatus.RSSI,
		MotorCount: len(d.MotorStatus),
		MotorsSeen: len(d.MotorStatus) > 0,
	}
	if st.PoseValid {
		p := d.LocalizationStatus.Position
		st.X, st.Y, st.YawDeg = p.X, p.Y, p.Theta
		st.Velocity = d.LocalizationStatus.Velocity
	}
	// An empty motor_status means driver_manager is not publishing; the PPO/STAND in low_level_mode
	// is then a default, not a reading, and must not be treated as STAND.
	if !st.MotorsSeen {
		st.Motion, st.Policy = MotionUnknown, PolicyUnknown
	}
	for _, m := range d.MotorStatus {
		if m.Error != 0 {
			st.MotorFaults = append(st.MotorFaults, m.Name)
		}
		if m.Temperature >= cfg.MotorHotC {
			st.HotMotors = append(st.HotMotors, m.Name)
		}
	}
	return st
}

// transitions compares the previous and current states and returns the wake reasons and the updated battery notification threshold.
func transitions(prev, cur RobotStatus, battNotify int, cfg RobotStateConfig) ([]string, int) {
	var r []string
	if cur.Mode != prev.Mode {
		r = append(r, "mode_changed")
	}
	if cur.State != prev.State {
		switch {
		case cur.State == StateError:
			r = append(r, "state_error")
		case cur.State == StateUninitialized:
			r = append(r, "state_uninitialized")
		case Locked(prev.State):
			r = append(r, "state_released")
		}
	}
	if cur.Motion != prev.Motion {
		switch cur.Motion {
		case MotionEstop:
			r = append(r, "estop")
		case MotionDamping:
			r = append(r, "damping")
		case MotionUnknown:
			r = append(r, "motion_unknown")
		}
	}
	if cur.PoseValid != prev.PoseValid {
		if cur.PoseValid {
			r = append(r, "pose_available")
		} else {
			r = append(r, "pose_lost")
		}
	}
	if cur.Map != prev.Map {
		r = append(r, "map_changed")
	}
	if prev.MotorsSeen && !cur.MotorsSeen {
		r = append(r, "motors_missing")
	}
	if hasNew(prev.MotorFaults, cur.MotorFaults) {
		r = append(r, "motor_fault")
	}
	if hasNew(prev.HotMotors, cur.HotMotors) {
		r = append(r, "motor_hot")
	}

	// Battery: handle recovery first (hysteresis), then check whether a new threshold was crossed downward.
	th := cfg.BatteryThresholds
	for battNotify != 0 && cur.Battery >= battNotify+cfg.BatteryHysteresis {
		battNotify = nextHigher(th, battNotify)
	}
	if lvl := BatteryLevel(cur.Battery, th); lvl != 0 && (battNotify == 0 || lvl < battNotify) {
		r = append(r, fmt.Sprintf("battery_low_%d", lvl))
		battNotify = lvl
	}
	return r, battNotify
}

// BatteryLevel returns the lowest threshold pct has reached (pct <= threshold); 0 if above all thresholds.
func BatteryLevel(pct int, thresholds []int) int {
	lvl := 0
	for _, t := range thresholds {
		if pct <= t && (lvl == 0 || t < lvl) {
			lvl = t
		}
	}
	return lvl
}

// nextHigher returns the next threshold above t; 0 if t is already the highest.
func nextHigher(thresholds []int, t int) int {
	next := 0
	for _, x := range thresholds {
		if x > t && (next == 0 || x < next) {
			next = x
		}
	}
	return next
}

// hasNew reports whether cur has any element that prev does not.
func hasNew(prev, cur []string) bool {
	for _, c := range cur {
		if !slices.Contains(prev, c) {
			return true
		}
	}
	return false
}

// formatRobot produces the text for the LLM. Every anomaly states directly "what not to do".
// This text is part of the prompt, so it stays in English.
func formatRobot(st RobotStatus, cfg RobotStateConfig) string {
	var parts []string

	if st.Mode == ModeAuto {
		parts = append(parts, "mode AUTO")
	} else {
		parts = append(parts, fmt.Sprintf("mode %s — agent must not act", st.Mode))
	}

	switch st.State {
	case StateError:
		parts = append(parts, fmt.Sprintf("state ERROR (%s) — locked until an operator releases it; do not issue any task, notify the operator", st.StateMsg))
	case StateUninitialized:
		parts = append(parts, fmt.Sprintf("state UNINITIALIZED (%s) — an operator must confirm the position first; do not issue any task", st.StateMsg))
	}

	switch st.Motion {
	case MotionEstop:
		parts = append(parts, "motion ESTOP — robot is emergency-stopped, do not issue any task")
	case MotionDamping:
		parts = append(parts, "motion DAMPING — motors are limp, do not issue any task")
	case MotionUnknown:
		parts = append(parts, "motion UNKNOWN — do not issue motion tasks")
	default:
		m := "motion " + st.Motion
		if st.Policy != policyDefault {
			m += fmt.Sprintf(" (policy %s)", st.Policy)
		}
		parts = append(parts, m)
	}

	if st.PoseValid {
		parts = append(parts, fmt.Sprintf("pose (%.1f, %.1f, %.0f°) on map %q", st.X, st.Y, st.YawDeg, st.Map))
		if st.Velocity >= movingThreshold {
			parts = append(parts, fmt.Sprintf("moving %.2f m/s", st.Velocity))
		}
	} else {
		parts = append(parts, fmt.Sprintf("pose NOT available on map %q — do not issue MOVE tasks", st.Map))
	}

	b := fmt.Sprintf("battery %d%%", st.Battery)
	switch {
	case st.Battery <= cfg.BatteryCritPct:
		b += " (CRITICAL)"
	case st.Battery <= cfg.BatteryLowPct:
		b += " (LOW)"
	}
	parts = append(parts, b)

	if st.RSSI != 0 {
		parts = append(parts, fmt.Sprintf("wifi %d dBm", st.RSSI))
	}

	switch {
	case !st.MotorsSeen:
		parts = append(parts, "motor telemetry missing — driver_manager may be down")
	case len(st.MotorFaults) > 0 || len(st.HotMotors) > 0:
		if len(st.MotorFaults) > 0 {
			parts = append(parts, "motor faults: "+strings.Join(st.MotorFaults, ", "))
		}
		if len(st.HotMotors) > 0 {
			parts = append(parts, fmt.Sprintf("motors hot (>=%d°C): %s", cfg.MotorHotC, strings.Join(st.HotMotors, ", ")))
		}
	default:
		parts = append(parts, fmt.Sprintf("%d motors ok", st.MotorCount))
	}

	return strings.Join(parts, "; ") + "."
}
