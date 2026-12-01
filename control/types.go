package control

import (
	"encoding/json"
	"math"
	"time"
)

// EventKind 是事件流水的类型。
type EventKind string

const (
	EventThrottle EventKind = "throttle" // 压功率
	EventRelease  EventKind = "release"  // 放开
	EventAlert    EventKind = "alert"    // 压到下限仍不够, 建议关机
	EventArm      EventKind = "arm"      // 比赛前预降
	EventIncident EventKind = "incident" // 接近跳闸(热累积过高)标记, 供复盘
)

// Event 记录一次压功率/放开/告警, 事后复盘的数据源。
type Event struct {
	Seq       int           `json:"seq"`
	At        time.Duration `json:"at"`
	Kind      EventKind     `json:"kind"`
	StoreID   string        `json:"storeId"`
	CircuitID string        `json:"circuitId"`
	MachineID string        `json:"machineId"`
	OldCapW   float64       `json:"oldCapW"`
	NewCapW   float64       `json:"newCapW"`
	DeltaW    float64       `json:"deltaW"` // 正数=压低, 负数=放开
	Reason    string        `json:"reason"`
}

// ShutdownSuggestion 是建议关机的一台机器。
type ShutdownSuggestion struct {
	MachineID string  `json:"machineId"`
	Name      string  `json:"name"`
	Impact    float64 `json:"impact"`
	CurrentW  float64 `json:"currentW"` // 关机可立刻省下的功率
	CircuitID string  `json:"circuitId"`
}

// Alert 是"全部压到下限仍不够"的提前告警。
type Alert struct {
	At            time.Duration        `json:"at"`
	CircuitID     string               `json:"circuitId"`
	ShortfallW    float64              `json:"shortfallW"`
	ProjectedTTTS float64              `json:"-"` // JSON 通过 MarshalJSON 输出, Inf→null
	Suggestions   []ShutdownSuggestion `json:"suggestions"`
	LeadTimeS     float64              `json:"-"` // 自测填充: 距跳闸的提前量
}

// MarshalJSON 把无穷跳闸时间编码为 null(语义: 该工况下不会热跳闸)。
func (a Alert) MarshalJSON() ([]byte, error) {
	type alias struct {
		At            time.Duration        `json:"at"`
		CircuitID     string               `json:"circuitId"`
		ShortfallW    float64              `json:"shortfallW"`
		ProjectedTTTS *float64             `json:"projectedTttS"`
		Suggestions   []ShutdownSuggestion `json:"suggestions"`
	}
	x := alias{At: a.At, CircuitID: a.CircuitID, ShortfallW: a.ShortfallW, Suggestions: a.Suggestions}
	if !math.IsInf(a.ProjectedTTTS, 1) {
		v := a.ProjectedTTTS
		x.ProjectedTTTS = &v
	}
	return json.Marshal(x)
}

// MachineWC 是控制器对单机的最坏情况估计。
type MachineWC struct {
	MachineID string  `json:"machineId"`
	EstimateW float64 `json:"estimateW"`
	Stale     bool    `json:"stale"`
	Protected bool    `json:"protected"`
	HeadroomW float64 `json:"headroomW"` // 当前还能再压多少
	AtFloor   bool    `json:"atFloor"`
}

// CircuitDecision 是一条电路一个控制周期的决策快照。
type CircuitDecision struct {
	At            time.Duration `json:"at"`
	CircuitID     string        `json:"circuitId"`
	TrueW         float64       `json:"trueW"`
	WorstCaseW    float64       `json:"worstCaseW"`
	RatingW       float64       `json:"ratingW"`
	Theta         float64       `json:"theta"`
	InstantRatio  float64       `json:"instantRatio"`
	ProjectedTTTS float64       `json:"projectedTttS"`
	MarginW       float64       `json:"marginW"`   // 距额定的余量(最坏情况口径)
	MarginPct     float64       `json:"marginPct"` // 余量百分比, 负=过载
	Armed         bool          `json:"armed"`
	Alert         *Alert        `json:"alert,omitempty"`
	Machines      []MachineWC   `json:"machines"`
}
