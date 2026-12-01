package sim

import (
	"math"
	"math/rand/v2"
	"time"
)

const (
	DefaultTickInterval   = time.Second
	DefaultSensorInterval = 3 * time.Second
	DefaultSensorDelay    = 2 * time.Second
	DefaultLossRate       = 0.01
	// StaleThreshold: 读数超过该年龄视为丢失, 控制器按上限处理。
	StaleThreshold = 6 * time.Second
	// MaxRampWps: 负载每秒最快爬升功率(W/s), 最坏情况估计使用。
	MaxRampWps = 300.0
)

// ForceWindow 强制一批机器在某时段进入指定工况(压测/比赛场景)。
type ForceWindow struct {
	MachineIDs []string
	Regime     Regime
	Start      time.Duration
	End        time.Duration
}

// LossWindow 在某时段提高一批机器的读数丢失率。
type LossWindow struct {
	MachineIDs []string
	Start      time.Duration
	End        time.Duration
	Rate       float64
}

// Config 是仿真参数。
type Config struct {
	TickInterval   time.Duration
	SensorInterval time.Duration
	SensorDelay    time.Duration
	BaseLossRate   float64
}

func DefaultConfig() Config {
	return Config{
		TickInterval:   DefaultTickInterval,
		SensorInterval: DefaultSensorInterval,
		SensorDelay:    DefaultSensorDelay,
		BaseLossRate:   DefaultLossRate,
	}
}

type pendingReading struct {
	machineID string
	reading   Reading
	arriveAt  time.Duration
}

// Simulator 在一个进程内模拟全部机器、传感器与空开。
type Simulator struct {
	venue *Venue
	cfg   Config
	rng   *rand.Rand

	now  time.Duration
	tick int

	machineRT map[string]*MachineRT
	circuitRT map[string]*CircuitRT

	pending []pendingReading

	forceWindows []ForceWindow
	lossWindows  []LossWindow

	// 每台机器下一次采样时刻、当前工况。
	nextSample map[string]time.Duration
	regime     map[string]Regime

	lostCount    map[string]int
	sampleCount  map[string]int
	breakerTrips []string
}

// New 创建仿真器并初始化运行时状态。
func New(venue *Venue, cfg Config, seed uint64) *Simulator {
	s := &Simulator{
		venue:       venue,
		cfg:         cfg,
		rng:         rand.New(rand.NewPCG(seed^0x9e3779b97f4a7c15, seed*31+7)),
		machineRT:   map[string]*MachineRT{},
		circuitRT:   map[string]*CircuitRT{},
		nextSample:  map[string]time.Duration{},
		regime:      map[string]Regime{},
		lostCount:   map[string]int{},
		sampleCount: map[string]int{},
	}
	for _, m := range venue.Machines {
		s.machineRT[m.ID] = &MachineRT{
			Cap:             m.NominalCap,
			LastCapChangeAt: -time.Hour,
			Powered:         true,
		}
		// 采样时刻错开, 避免同一时刻全部上报。
		s.nextSample[m.ID] = time.Duration(s.rng.IntN(3000)) * time.Millisecond
		s.regime[m.ID] = RegimeLight
	}
	for _, c := range venue.Circuits {
		s.circuitRT[c.ID] = &CircuitRT{}
	}
	return s
}

func (s *Simulator) Venue() *Venue                  { return s.venue }
func (s *Simulator) Now() time.Duration             { return s.now }
func (s *Simulator) TickIndex() int                 { return s.tick }
func (s *Simulator) RT(mid string) MachineRT        { return *s.machineRT[mid] }
func (s *Simulator) CircuitRT(cid string) CircuitRT { return *s.circuitRT[cid] }
func (s *Simulator) LostCount(mid string) int       { return s.lostCount[mid] }
func (s *Simulator) SampleCount(mid string) int     { return s.sampleCount[mid] }
func (s *Simulator) TrippedCircuits() []string      { return append([]string(nil), s.breakerTrips...) }
func (s *Simulator) Regime(mid string) Regime       { return s.regime[mid] }

func (s *Simulator) AddForceWindow(fw ForceWindow) { s.forceWindows = append(s.forceWindows, fw) }
func (s *Simulator) AddLossWindow(lw LossWindow) {
	s.lossWindows = append(s.lossWindows, lw)
}

// SetCap 修改机器功率上限, 强制收敛在 [MinPower, NominalCap]。
// 返回是否实际发生变化。步长/频率约束由控制器保证, 这里只兜底。
func (s *Simulator) SetCap(mid string, capW float64) bool {
	m := s.venue.Machine(mid)
	rt := s.machineRT[mid]
	if m == nil || rt == nil || !rt.Powered {
		return false
	}
	if capW < m.MinPower {
		capW = m.MinPower
	}
	if capW > m.NominalCap {
		capW = m.NominalCap
	}
	if math.Abs(capW-rt.Cap) < 0.01 {
		return false
	}
	rt.Cap = round1(capW)
	rt.LastCapChangeAt = s.now
	return true
}

// PowerOff 模拟关机(压测告警后的人工/自动处置)。
func (s *Simulator) PowerOff(mid string) {
	if rt := s.machineRT[mid]; rt != nil {
		rt.Powered = false
		rt.TruePowerW = 0
		rt.DemandW = 0
	}
}

// ActiveSchedule 返回当前生效的比赛登记。
func (s *Simulator) ActiveSchedule() *MatchSchedule {
	for i := range s.venue.Schedules {
		sc := &s.venue.Schedules[i]
		if s.now >= sc.StartTime && s.now < sc.EndTime {
			return sc
		}
	}
	return nil
}

// IsProtectedAt 判断机器在 t 时刻是否受比赛保护(比赛时段内的比赛机)。
func (s *Simulator) IsProtectedAt(m *Machine, t time.Duration) bool {
	if !m.IsComp {
		return false
	}
	for i := range s.venue.Schedules {
		sc := &s.venue.Schedules[i]
		if sc.StoreID == m.StoreID && t >= sc.StartTime && t < sc.EndTime {
			return true
		}
	}
	return false
}

// forcedRegime 返回强制工况与是否存在强制。
func (s *Simulator) forcedRegime(mid string) (Regime, bool) {
	for _, fw := range s.forceWindows {
		if s.now < fw.Start || s.now >= fw.End {
			continue
		}
		for _, id := range fw.MachineIDs {
			if id == mid {
				return fw.Regime, true
			}
		}
	}
	return RegimeIdle, false
}

func (s *Simulator) matchForcesFull(m *Machine) bool {
	if !m.IsComp {
		return false
	}
	for i := range s.venue.Schedules {
		sc := &s.venue.Schedules[i]
		if sc.StoreID == m.StoreID && s.now >= sc.StartTime && s.now < sc.EndTime {
			return true
		}
	}
	return false
}

func (s *Simulator) lossRate(mid string) float64 {
	rate := s.cfg.BaseLossRate
	for _, lw := range s.lossWindows {
		if s.now < lw.Start || s.now >= lw.End {
			continue
		}
		for _, id := range lw.MachineIDs {
			if id == mid {
				rate = math.Max(rate, lw.Rate)
			}
		}
	}
	return rate
}

// Tick 推进一个仿真步。
func (s *Simulator) Tick() {
	s.now += s.cfg.TickInterval
	s.tick++
	dtSec := s.cfg.TickInterval.Seconds()

	// 1. 工况与负载需求。
	for _, m := range s.venue.Machines {
		rt := s.machineRT[m.ID]
		if !rt.Powered {
			continue
		}
		reg := s.regime[m.ID]
		if r, ok := s.forcedRegime(m.ID); ok {
			reg = r
		} else if s.matchForcesFull(m) {
			reg = RegimeFull
		} else {
			reg = s.transition(reg)
		}
		s.regime[m.ID] = reg

		target := m.NominalCap * regimeFrac(reg)
		// 负载按最大爬升/回落速率逼近目标, 模拟真实工况惯性。
		maxStep := MaxRampWps * dtSec
		switch {
		case rt.DemandW < target:
			rt.DemandW = math.Min(target, rt.DemandW+maxStep)
		case rt.DemandW > target:
			rt.DemandW = math.Max(target, rt.DemandW-maxStep)
		}
	}

	// 2. 实际功率 = min(需求, 上限), 带 ±1% 测量噪声。
	for _, m := range s.venue.Machines {
		rt := s.machineRT[m.ID]
		if !rt.Powered {
			continue
		}
		p := math.Min(rt.DemandW, rt.Cap)
		noise := 1.0 + (s.rng.Float64()-0.5)*0.02
		rt.TruePowerW = round1(p * noise)
	}

	// 3. 传感器采样(到点采样, 按丢失率丢弃, 否则进入延迟队列)。
	for _, m := range s.venue.Machines {
		rt := s.machineRT[m.ID]
		if !rt.Powered {
			continue
		}
		if s.now < s.nextSample[m.ID] {
			continue
		}
		s.nextSample[m.ID] = s.now + s.cfg.SensorInterval
		s.sampleCount[m.ID]++
		if s.rng.Float64() < s.lossRate(m.ID) {
			s.lostCount[m.ID]++
			continue
		}
		jitter := time.Duration((s.rng.Float64() - 0.5) * float64(time.Second))
		s.pending = append(s.pending, pendingReading{
			machineID: m.ID,
			reading:   Reading{At: s.now, PowerW: rt.TruePowerW},
			arriveAt:  s.now + s.cfg.SensorDelay + jitter,
		})
	}

	// 4. 延迟读数到达。
	rem := s.pending[:0]
	for _, pr := range s.pending {
		if pr.arriveAt <= s.now {
			rt := s.machineRT[pr.machineID]
			rt.HasReading = true
			rt.LastReadingAt = pr.reading.At
			rt.LastReadingValue = pr.reading.PowerW
		} else {
			rem = append(rem, pr)
		}
	}
	s.pending = rem

	// 5. 电路汇总与空开热累积。
	for _, c := range s.venue.Circuits {
		crt := s.circuitRT[c.ID]
		if crt.Tripped {
			continue
		}
		var sum float64
		for _, mid := range c.MachineIDs {
			sum += s.machineRT[mid].TruePowerW
		}
		crt.LastTrueW = round1(sum)
		r := sum / c.Breaker.RatingW
		// 电磁瞬时跳闸。
		if r >= c.Breaker.InstantRatio {
			s.trip(c, crt)
			continue
		}
		crt.Theta = ThermalStep(crt.Theta, r, dtSec, c.Breaker.K)
		if crt.Theta >= 1.0 {
			s.trip(c, crt)
		}
	}
}

func (s *Simulator) trip(c *Circuit, crt *CircuitRT) {
	crt.Tripped = true
	crt.Theta = 1.0
	crt.TripAt = s.now
	s.breakerTrips = append(s.breakerTrips, c.ID)
	for _, mid := range c.MachineIDs {
		s.PowerOff(mid)
	}
}

// transition 以小概率在工况间游走, 非强制时使用。
func (s *Simulator) transition(r Regime) Regime {
	if s.rng.Float64() >= 0.08 {
		return r
	}
	delta := 1
	if s.rng.Float64() < 0.5 {
		delta = -1
	}
	n := int(r) + delta
	if n < 0 {
		n = 0
	}
	if n > int(RegimeFull) {
		n = int(RegimeFull)
	}
	return Regime(n)
}

// ReadingStale 判断机器当前读数是否不可用(丢失/超时), 控制器据此按上限处理。
func (s *Simulator) ReadingStale(mid string) bool {
	rt := s.machineRT[mid]
	if !rt.HasReading {
		return true
	}
	return s.now-rt.LastReadingAt > StaleThreshold
}
