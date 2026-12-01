package control

import (
	"math"
	"sort"
	"strconv"
	"time"

	"powermgr/sim"
)

// item 是控制器内部对单机一个控制周期的视图。
type item struct {
	m     *sim.Machine
	rt    sim.MachineRT
	stale bool
	wc    float64
	prot  bool
}

const (
	// HorizonSec 是控制安全视距: 读数几秒才更新一次, 控制器必须保证
	// 在该视距内即使功率按最快速度爬升也不会触发热跳闸。
	HorizonSec = 4.0
	// NearTripTheta 热累积超过该值打 incident 标记, 供复盘检索。
	NearTripTheta = 0.6
	// AlertCooldown 同一条电路告警去重间隔。
	AlertCooldown = 10 * time.Second
	// MaxOverloadBand 控制器允许的短时过载管理带(短时间超一点不压)。
	MaxOverloadBand = 1.15
	// CoolingTheta1/Theta2: 热累积偏高时主动收紧, 给空开散热。
	CoolingTheta1 = 0.6
	CoolingTheta2 = 0.8
	// ActionTheta/Hysteresis: 压/放切换带与迟滞。
	ActionTheta = 0.35
	Hysteresis  = 0.05
	// ReserveTarget 赛前预降时, 为比赛机预留的满载功率比例。
	ReserveTarget = 1.0
)

// Simulator 是控制器依赖的仿真访问接口(生产环境替换为真实采集/下发实现)。
type Simulator interface {
	Now() time.Duration
	Venue() *sim.Venue
	RT(mid string) sim.MachineRT
	CircuitRT(cid string) sim.CircuitRT
	ReadingStale(mid string) bool
	IsProtectedAt(m *sim.Machine, t time.Duration) bool
	SetCap(mid string, capW float64) bool
	ActiveSchedule() *sim.MatchSchedule
}

// Controller 按电路容量和空开跳闸特性控制机器功率上限。
type Controller struct {
	s Simulator

	events      []Event
	seq         int
	alerts      []Alert
	lastAlertAt map[string]time.Duration

	lastDecision map[string]CircuitDecision
}

func New(s Simulator) *Controller {
	return &Controller{
		s:            s,
		lastAlertAt:  map[string]time.Duration{},
		lastDecision: map[string]CircuitDecision{},
	}
}

func (c *Controller) Events() []Event                       { return c.events }
func (c *Controller) Alerts() []Alert                       { return c.alerts }
func (c *Controller) Decisions() map[string]CircuitDecision { return c.lastDecision }

// Tick 跑一个控制周期, 每条电路独立决策。
func (c *Controller) Tick() {
	now := c.s.Now()
	venue := c.s.Venue()

	// 比赛登记的参赛机器集合 + 预降阶段的预降目标。
	active := c.s.ActiveSchedule()
	var protected map[string]bool
	if active != nil {
		protected = map[string]bool{}
		for _, mid := range active.MachineIDs {
			protected[mid] = true
		}
	}
	armedStore, armedMachines := c.armWindow(now)

	// 进入比赛保护的机器必须放开到额定: 预降阶段它们不在预降名单里,
	// 但若上一场景残留了压低的 cap, 这里按步长/频率约束逐步恢复。
	for _, m := range venue.Machines {
		if !c.s.IsProtectedAt(m, now) && !protected[m.ID] {
			continue
		}
		rt := c.s.RT(m.ID)
		if !rt.Powered || rt.Cap >= m.NominalCap-0.5 || !c.adjustable(rt, now) {
			continue
		}
		newCap := math.Min(m.NominalCap, rt.Cap+m.StepLimit)
		if c.s.SetCap(m.ID, newCap) {
			c.emit(EventRelease, venue.Circuit(m.CircuitID), m.ID,
				rt.Cap, newCap, "比赛机保护, 恢复额定上限")
		}
	}

	for _, circuit := range venue.Circuits {
		crt := c.s.CircuitRT(circuit.ID)
		if crt.Tripped {
			continue
		}
		dec := c.decideCircuit(circuit, now, protected, armedStore, armedMachines)
		c.lastDecision[circuit.ID] = dec
		if dec.Theta >= NearTripTheta {
			c.emit(EventIncident, circuit, "", 0, 0,
				"热累积达 "+pct(dec.Theta)+", 接近跳闸, ttt="+secs(dec.ProjectedTTTS)+"s")
		}
	}
}

// armWindow 返回当前处于赛前预降窗口的门店与比赛机集合。
func (c *Controller) armWindow(now time.Duration) (storeID string, compMachines map[string]bool) {
	venue := c.s.Venue()
	for i := range venue.Schedules {
		sc := &venue.Schedules[i]
		from := sc.StartTime - sc.ArmLead
		if now >= from && now < sc.StartTime {
			set := map[string]bool{}
			for _, m := range venue.Machines {
				if m.StoreID == sc.StoreID && m.IsComp {
					set[m.ID] = true
				}
			}
			return sc.StoreID, set
		}
	}
	return "", nil
}

// worstCase 估算单机在 HorizonSec 内可能涨到的最坏功率。
// 读数丢失/超期不能当零, 按当前上限处理。
func (c *Controller) worstCase(rt sim.MachineRT, stale bool) float64 {
	if stale {
		return rt.Cap
	}
	base := rt.LastReadingValue
	est := base + sim.MaxRampWps*HorizonSec
	if est > rt.Cap {
		est = rt.Cap
	}
	return est
}

func (c *Controller) decideCircuit(
	circuit *sim.Circuit,
	now time.Duration,
	protected map[string]bool,
	armedStore string,
	armedMachines map[string]bool,
) CircuitDecision {
	spec := circuit.Breaker
	crt := c.s.CircuitRT(circuit.ID)

	dec := CircuitDecision{
		At:           now,
		CircuitID:    circuit.ID,
		TrueW:        crt.LastTrueW,
		RatingW:      spec.RatingW,
		Theta:        crt.Theta,
		InstantRatio: spec.InstantRatio,
	}

	items := make([]*item, 0, len(circuit.MachineIDs))
	var wcSum float64
	for _, mid := range circuit.MachineIDs {
		m := c.s.Venue().Machine(mid)
		rt := c.s.RT(mid)
		if !rt.Powered {
			continue
		}
		stale := c.s.ReadingStale(mid)
		wc := c.worstCase(rt, stale)
		prot := c.s.IsProtectedAt(m, now) || protected[mid]
		items = append(items, &item{m: m, rt: rt, stale: stale, wc: wc, prot: prot})
		wcSum += wc
	}
	dec.WorstCaseW = round1(wcSum)
	dec.MarginW = round1(spec.RatingW - wcSum)
	dec.MarginPct = round2((spec.RatingW - wcSum) / spec.RatingW)
	rWC := wcSum / spec.RatingW
	dec.ProjectedTTTS = round1(sim.TimeToTrip(crt.Theta, rWC, spec.K))
	for _, it := range items {
		dec.Machines = append(dec.Machines, MachineWC{
			MachineID: it.m.ID,
			EstimateW: round1(it.wc),
			Stale:     it.stale,
			Protected: it.prot,
			HeadroomW: round1(it.rt.Cap - it.m.MinPower),
			AtFloor:   it.rt.Cap <= it.m.MinPower+0.5,
		})
	}

	// ---- 目标功率: 按反时限特性求"跳闸前留足 HorizonSec 余量"的上限 ----
	target := spec.RatingW * MaxOverloadBand
	if tTherm := spec.RatingW * sim.ThermalTargetRatio(crt.Theta, spec.K, HorizonSec); tTherm < target {
		target = tTherm
	}
	// 热累积偏高时平滑收紧给空开散热(线性, 避免阈值附近振荡)。
	if crt.Theta >= CoolingTheta1 {
		factor := 0.95 - 0.10*(crt.Theta-CoolingTheta1)/(CoolingTheta2-CoolingTheta1)
		target = math.Min(target, spec.RatingW*factor)
	}

	// ---- 赛前预降: 给比赛机留满载余量。计划性动作, 独立于热/过载闸门 ----
	armedHere := armedStore == circuit.StoreID && armedMachines != nil
	var armNeed float64
	if armedHere {
		var compNominal float64
		for _, it := range items {
			if armedMachines[it.m.ID] {
				compNominal += it.m.NominalCap
			}
		}
		// 非比赛机需要让出的功率 = 预留给比赛机的满载余量 - 当前电路余量。
		armNeed = compNominal*ReserveTarget - (spec.RatingW - wcSum)
		if armNeed > 0.5 {
			c.throttle(circuit, items, armNeed, now, &dec, true)
			dec.Armed = true
			// 预降后重算最坏总量。
			wcSum = 0
			for _, it := range items {
				wcSum += math.Min(it.wc, c.s.RT(it.m.ID).Cap)
			}
		}
	}

	// 压/放逻辑:
	//   - 最坏情况估计只用来量化热安全(ttt/θ)与告警提前量, 不直接驱动压功率,
	//     否则高负载机器的估计永远贴着 cap, 一旦压下就再也放不开;
	//   - 用需求侧总量(放开 cap 后会达到的功率)判断是否过载: 若比较被 cap
	//     限死的真实功率, 压得越狠越显得"过载", cap 会永久卡死在下限;
	//   - 需求超额定 5% 或 θ 进入高位带才削减, 否则按步长放开, 下一周期重评。
	var demandSum float64
	for _, it := range items {
		demandSum += math.Min(it.rt.DemandW, it.m.NominalCap)
	}
	need := 0.0
	overloaded := demandSum > spec.RatingW*1.05
	hot := crt.Theta >= ActionTheta+Hysteresis
	if overloaded || hot {
		need = wcSum - target
	}
	if need > 0.5 {
		c.throttle(circuit, items, need, now, &dec, false)
	} else if !overloaded && !hot && !armedHere {
		c.release(circuit, items, spec.RatingW, now, false)
	}

	// 重新计算决策后的 ttt/余量(基于调整后的 cap 理论上界)。
	var postWorst float64
	for i, it := range items {
		newCap := c.s.RT(it.m.ID).Cap
		post := math.Min(it.wc, newCap)
		postWorst += post
		dec.Machines[i].EstimateW = round1(post)
		dec.Machines[i].HeadroomW = round1(newCap - it.m.MinPower)
		dec.Machines[i].AtFloor = newCap <= it.m.MinPower+0.5
	}
	dec.WorstCaseW = round1(postWorst)
	dec.MarginW = round1(spec.RatingW - postWorst)
	dec.MarginPct = round2((spec.RatingW - postWorst) / spec.RatingW)
	dec.ProjectedTTTS = round1(sim.TimeToTrip(crt.Theta, postWorst/spec.RatingW, spec.K))
	return dec
}

// adjustable 判断机器本周期能否调整(每台机器每秒最多一次)。
func (c *Controller) adjustable(rt sim.MachineRT, now time.Duration) bool {
	return now-rt.LastCapChangeAt >= time.Second
}

// throttle 把需要削减的功率分配给可压机器: 非保护机优先, 关机影响小的优先。
func (c *Controller) throttle(circuit *sim.Circuit, items []*item, excess float64,
	now time.Duration, dec *CircuitDecision, armed bool) {
	cand := make([]*item, 0, len(items))
	for _, it := range items {
		if it.prot || !c.adjustable(it.rt, now) {
			continue
		}
		if it.rt.Cap > it.m.MinPower+0.5 {
			cand = append(cand, it)
		}
	}
	// 影响小的先压; 同影响按可压空间大的先压, 减少被调动的机器数。
	sort.SliceStable(cand, func(i, j int) bool {
		if cand[i].m.Impact != cand[j].m.Impact {
			return cand[i].m.Impact < cand[j].m.Impact
		}
		return (cand[i].rt.Cap - cand[i].m.MinPower) > (cand[j].rt.Cap - cand[j].m.MinPower)
	})

	remaining := excess
	for _, it := range cand {
		if remaining <= 0.5 {
			break
		}
		head := it.rt.Cap - it.m.MinPower
		cut := math.Min(head, math.Min(it.m.StepLimit, remaining))
		if cut < 0.5 {
			continue
		}
		newCap := it.rt.Cap - cut
		reason := "过载反时限控制"
		if armed {
			reason = "赛前预降腾余量"
		}
		if c.applyCap(circuit, it, newCap, cut, reason, now) {
			remaining -= cut
		}
	}

	// 能压的都压到下限还不够 → 提前告警 + 关机建议(按影响从小到大)。
	if remaining > 0.5 {
		c.raiseAlert(circuit, items, remaining, now, dec)
	}
}

// release 在有余量时逐步放开上限, 同样受步长/频率限制。
func (c *Controller) release(circuit *sim.Circuit, items []*item, _ float64,
	now time.Duration, armed bool) {
	cand := make([]*item, 0, len(items))
	for _, it := range items {
		if it.prot || armed || !c.adjustable(it.rt, now) {
			continue
		}
		if it.rt.Cap < it.m.NominalCap-0.5 {
			cand = append(cand, it)
		}
	}
	if len(cand) == 0 {
		return
	}
	// 先放开影响小的机器, 风格与压功率对称、结果确定。
	sort.SliceStable(cand, func(i, j int) bool {
		if cand[i].m.Impact != cand[j].m.Impact {
			return cand[i].m.Impact < cand[j].m.Impact
		}
		return cand[i].m.ID < cand[j].m.ID
	})

	// 放开安全性由 decideCircuit 的 θ 闸门统一保证; 这里逐机按步长恢复,
	// 下一周期重新做最坏估计与热判断, 形成闭环。
	for _, it := range cand {
		up := math.Min(it.m.StepLimit, it.m.NominalCap-it.rt.Cap)
		if up < 0.5 {
			continue
		}
		newCap := it.rt.Cap + up
		if c.applyCap(circuit, it, newCap, -up, "余量恢复, 放开功率", now) {
			it.rt = c.s.RT(it.m.ID)
		}
	}
}

func (c *Controller) applyCap(circuit *sim.Circuit, it *item, newCap, cutW float64,
	reason string, now time.Duration) bool {
	old := it.rt.Cap
	if !c.s.SetCap(it.m.ID, newCap) {
		return false
	}
	kind := EventThrottle
	if cutW < 0 {
		kind = EventRelease
	}
	if reason == "赛前预降腾余量" {
		kind = EventArm
	}
	c.emit(kind, circuit, it.m.ID, old, newCap, reason)
	it.rt = c.s.RT(it.m.ID)
	return true
}

// raiseAlert 生成告警并按影响从小到大列出建议关机机器。
func (c *Controller) raiseAlert(circuit *sim.Circuit, items []*item, shortfall float64,
	now time.Duration, dec *CircuitDecision) {
	if last, ok := c.lastAlertAt[circuit.ID]; ok && now-last < AlertCooldown {
		return
	}
	c.lastAlertAt[circuit.ID] = now

	sug := make([]ShutdownSuggestion, 0, len(items))
	for _, it := range items {
		if !it.rt.Powered {
			continue
		}
		sug = append(sug, ShutdownSuggestion{
			MachineID: it.m.ID,
			Name:      it.m.Name,
			Impact:    it.m.Impact,
			CurrentW:  round1(math.Min(it.rt.TruePowerW, it.rt.Cap)),
			CircuitID: circuit.ID,
		})
	}
	sort.SliceStable(sug, func(i, j int) bool {
		if sug[i].Impact != sug[j].Impact {
			return sug[i].Impact < sug[j].Impact
		}
		return sug[i].MachineID < sug[j].MachineID
	})

	crt := c.s.CircuitRT(circuit.ID)
	rWC := dec.WorstCaseW / circuit.Breaker.RatingW
	ttt := sim.TimeToTrip(crt.Theta, rWC, circuit.Breaker.K)
	alert := Alert{
		At:            now,
		CircuitID:     circuit.ID,
		ShortfallW:    round1(shortfall),
		ProjectedTTTS: round1(ttt),
		Suggestions:   sug,
	}
	c.alerts = append(c.alerts, alert)
	dec.Alert = &alert
	c.emit(EventAlert, circuit, "", 0, 0,
		"全部机器已压到开机下限仍缺 "+watt(shortfall)+", 建议按序列关机, 预计 "+secs(ttt)+"s 内跳闸")
}

func (c *Controller) emit(kind EventKind, circuit *sim.Circuit, mid string, oldCap, newCap float64, reason string) {
	c.seq++
	c.events = append(c.events, Event{
		Seq:       c.seq,
		At:        c.s.Now(),
		Kind:      kind,
		StoreID:   circuit.StoreID,
		CircuitID: circuit.ID,
		MachineID: mid,
		OldCapW:   round1(oldCap),
		NewCapW:   round1(newCap),
		DeltaW:    round1(math.Abs(newCap - oldCap)),
		Reason:    reason,
	})
}

func round1(x float64) float64 { return math.Round(x*10) / 10 }
func round2(x float64) float64 { return math.Round(x*100) / 100 }
func pct(x float64) string     { return strconvFmt(100*x) + "%" }
func watt(x float64) string    { return strconvFmt(x) + "W" }
func secs(x float64) string {
	if math.IsInf(x, 1) {
		return "∞"
	}
	return strconvFmt(x)
}
func strconvFmt(x float64) string {
	return strconv.FormatFloat(math.Round(x*10)/10, 'f', -1, 64)
}
