package sim

import "math"

// ThermalStep 推进空开热累积量。
//
// theta: 当前累积量; r: 功率/额定; dtSec: 步长(s); k: 热时间常数。
// r > 1 累积热量, r <= 1 散热(θ 下降, 不会低于 0)。
func ThermalStep(theta, r, dtSec, k float64) float64 {
	next := theta + (r*r-1.0)*dtSec/k
	if next < 0 {
		return 0
	}
	return next
}

// TimeToTrip 返回在恒定倍率 r 下, 从当前 theta 到热跳闸还剩多少秒。
// r <= 1(不超额定)返回正无穷。
func TimeToTrip(theta, r, k float64) float64 {
	if r <= 1.0 {
		return math.Inf(1)
	}
	return (1.0 - theta) * k / (r*r - 1.0)
}

// ThermalTargetRatio 反解: 希望 ttt 至少为 horizonSec 时, 允许的最大 r。
func ThermalTargetRatio(theta, k, horizonSec float64) float64 {
	return math.Sqrt(1.0 + (1.0-theta)*k/horizonSec)
}
