package sim

import "time"

// Regime 是机器负载工况。
type Regime int

const (
	RegimeIdle Regime = iota
	RegimeLight
	RegimeMedium
	RegimeFull
)

func (r Regime) String() string {
	switch r {
	case RegimeIdle:
		return "idle"
	case RegimeLight:
		return "light"
	case RegimeMedium:
		return "medium"
	case RegimeFull:
		return "full"
	}
	return "unknown"
}

// regimeFrac 返回工况对应额定功率的比例。
func regimeFrac(r Regime) float64 {
	switch r {
	case RegimeIdle:
		return 0.22
	case RegimeLight:
		return 0.45
	case RegimeMedium:
		return 0.70
	case RegimeFull:
		return 1.0
	}
	return 0.5
}

// Machine 是一台电竞机的静态属性。
type Machine struct {
	ID          string  `json:"id"`
	Name        string  `json:"name"`
	StoreID     string  `json:"storeId"`
	RowID       string  `json:"rowId"`
	CircuitID   string  `json:"circuitId"`
	MinPower    float64 `json:"minPower"`   // 正常开机功率下限(W)
	NominalCap  float64 `json:"nominalCap"` // 可设功率上限的最大值(W)
	StepLimit   float64 `json:"stepLimit"`  // 单次调整最大幅度(W)
	MinInterval time.Duration
	IsComp      bool    `json:"isComp"` // 是否比赛机
	Impact      float64 `json:"impact"` // 关机影响分, 越小越优先被关
}

// BreakerSpec 是空开(断路器)的跳闸特性参数。
//
// 采用反时限热累积模型:
//
//	dθ/dt = (r² - 1) / K,  r = 当前功率 / 额定功率
//
// θ 累积到 1 即热跳闸; r >= InstantRatio 瞬时(电磁)跳闸。
// 由此 r=2 冷态跳闸时间 = K/3, 取 K=90s 时约 30s;
// 超得越少能撑越久, 低于额定不累积热量。
type BreakerSpec struct {
	ID           string  `json:"id"`
	RatingW      float64 `json:"ratingW"`      // 持续额定功率(W)
	InstantRatio float64 `json:"instantRatio"` // 瞬时跳闸倍数
	K            float64 `json:"k"`            // 热时间常数(s)
}

// Circuit 是一条带空开的电路。
type Circuit struct {
	ID         string      `json:"id"`
	Name       string      `json:"name"`
	StoreID    string      `json:"storeId"`
	Breaker    BreakerSpec `json:"breaker"`
	MachineIDs []string    `json:"machineIds"`
}

// Row 是一排机柜(展示维度, 与电路拓扑交叉)。
type Row struct {
	ID         string   `json:"id"`
	Name       string   `json:"name"`
	StoreID    string   `json:"storeId"`
	MachineIDs []string `json:"machineIds"`
}

// Store 是一个门店。
type Store struct {
	ID         string   `json:"id"`
	Name       string   `json:"name"`
	CircuitIDs []string `json:"circuitIds"`
	RowIDs     []string `json:"rowIds"`
}

// MatchSchedule 是提前登记的比赛时段。
type MatchSchedule struct {
	ID         string
	Name       string
	StoreID    string
	StartTime  time.Duration // 相对仿真启动
	EndTime    time.Duration
	ArmLead    time.Duration // 提前多久开始预降非比赛机
	MachineIDs []string      // 参赛机器
}

// Reading 是一次功率读数(采样时刻与到达时刻分开, 模拟传输延迟)。
type Reading struct {
	At     time.Duration
	PowerW float64
}

// MachineRT 是机器运行时状态。
type MachineRT struct {
	Cap              float64 // 当前功率上限(W)
	DemandW          float64 // 负载需求功率(未限幅)
	TruePowerW       float64 // 实际功率
	HasReading       bool
	LastReadingAt    time.Duration
	LastReadingValue float64
	LastCapChangeAt  time.Duration
	Powered          bool
}

// CircuitRT 是电路/空开运行时状态。
type CircuitRT struct {
	Theta     float64 // 热累积量 [0,1], 到 1 跳闸
	Tripped   bool
	TripAt    time.Duration
	LastTrueW float64
}

// Throttled 判断机器当前是否被限功率。
func (rt MachineRT) Throttled(m *Machine) bool {
	return rt.Powered && rt.Cap < m.NominalCap-0.5
}

// ReductionW 返回上限相对额定被压低了多少 W。
func (rt MachineRT) ReductionW(m *Machine) float64 {
	if !rt.Powered {
		return 0
	}
	return m.NominalCap - rt.Cap
}
