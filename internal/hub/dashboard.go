package hub

import (
	"fmt"
	"log"
	"strings"
	"time"
)

// 总览只汇总本次首页或搜索结果中的公开节点，复用卡片的快照和流量。
type dashboardData struct {
	TodayUp, TodayDown               int64
	MonthUp, MonthDown               int64
	TodayTotal, MonthTotal           int64
	TotalUp, TotalDown, TotalTraffic int64

	NetUp, NetDown int64 // 在线节点实时上下行合计（B/s）

	Points   []dashPoint // 全网最近一小时的上下行曲线
	PeakUp   int64       // 曲线上的上行峰值（B/s）
	PeakDown int64       // 曲线上的下行峰值（B/s）

	// ResPoints 是全网最近一小时的 CPU / 内存平均使用率（0–100）。
	// 和速率曲线同一时间窗、同一种分桶 —— 两张图叠在「全网速率」卡里，
	// 横轴必须对得上，否则看着像两台机器的数据。
	ResPoints []dashResPoint
	ResAvgCPU float64 // 窗口内 CPU 平均使用率（%）
	ResAvgMem float64 // 窗口内内存平均使用率（%）

	// 曲线的时段与刻度（服务端算好直接渲染）。
	// 为什么不放 JS 里算：刻度文字不能进 SVG（图用 preserveAspectRatio="none"
	// 拉伸，文字会变形），JS 又要判断柱状/折线分支才填得上 —— 而这两个值
	// 在服务端本来就是现成的（点集的时间戳 + 峰值），直接渲染最省事也最稳。
	SpanLabel string // 例如 "近 1 小时 · 14:05–15:05"
	ScaleMax  int64  // 刻度上限（上下行峰值的较大者，B/s）
	ScaleMid  int64  // 刻度中线（上限的一半）

	// 走势时间窗（?range=1h|6h|1d|7d|30d）。Range 是当前生效的窗，
	// RangeOpts 是全部可选项 —— 总览卡的切换按钮直接从这两块渲染。
	Range     string
	RangeOpts []rangeOpt
}

// dashPoint 是全网曲线上的一点：某个分钟桶内各节点速率之和。
type dashPoint struct {
	Ts   int64
	Up   int64
	Down int64
}

// dashResPoint 是全网占用率曲线上的一点：某个分钟桶内各节点的平均使用率。
type dashResPoint struct {
	Ts  int64
	CPU float64 // 平均 CPU 使用率（0–100）
	Mem float64 // 平均内存使用率（0–100）
}

// dashMaxPoints 是总览曲线的目标点数上限。600px 宽的图，
// 144 个点足够顺滑，再多只会让 SQL 分桶更碎。
const dashMaxPoints = 144

// dashSource 按窗口跨度挑数据源（表名 + 时间列 + 速率/占用率列名）。
// 阈值与 store.History 同一套：metrics_raw 默认只留 6 小时，
// 更长的窗必须读 rollup 层，否则曲线会凭空截断。
func dashSource(span time.Duration) (table, tsCol, upCol, downCol, cpuCol, memCol string) {
	switch {
	case span <= 2*time.Hour:
		return "metrics_raw", "ts", "net_up", "net_down", "cpu", "mem_used"
	case span <= 12*time.Hour:
		return "metrics_1m", "bucket", "net_up_avg", "net_down_avg", "cpu_avg", "mem_used_avg"
	case span <= 3*24*time.Hour:
		return "metrics_5m", "bucket", "net_up_avg", "net_down_avg", "cpu_avg", "mem_used_avg"
	case span <= 45*24*time.Hour:
		return "metrics_1h", "bucket", "net_up_avg", "net_down_avg", "cpu_avg", "mem_used_avg"
	default:
		return "metrics_1d", "bucket", "net_up_avg", "net_down_avg", "cpu_avg", "mem_used_avg"
	}
}

// dashNetPoints 取全网的上下行曲线：桶内先对每个节点求平均速率，
// 再把各节点相加，得到「全网这一刻的合计速率」。
// 窗口决定数据源（1 小时读原始表，更长的读 rollup）与归并步长，
// 点数控制在 dashMaxPoints 附近。
func (h *Hub) dashNetPoints(ids []string, win rangeWindow) []dashPoint {
	if len(ids) == 0 {
		return nil
	}
	now := time.Now().UnixMilli()
	from := now - win.dur.Milliseconds()
	table, tsCol, upCol, downCol, _, _ := dashSource(win.dur)
	ph := dashPlaceholders(len(ids))
	step := (win.dur.Milliseconds() + dashMaxPoints - 1) / dashMaxPoints
	if step < 1 {
		step = 1
	}

	// 两层聚合：内层按节点求桶内平均，外层跨节点求和。
	// AVG 的权重问题（长窗下各桶样本数不同）与 store.History 一样按简单平均处理。
	// ⚠️ b 必须是**毫秒时间戳**（(t/step)*step），不能只返回 t/step 的桶序号 ——
	// 时段说明会拿它当 UnixMilli 格式化，桶序号会被解析成 1970 年。
	q := fmt.Sprintf(`SELECT b, SUM(up), SUM(down) FROM (
SELECT (%[2]s / %[5]d) * %[5]d AS b, node_id, AVG(%[3]s) AS up, AVG(%[4]s) AS down
FROM %[1]s WHERE %[2]s >= ? AND %[2]s <= ? AND node_id IN (%[6]s)
GROUP BY b, node_id) GROUP BY b ORDER BY b`,
		table, tsCol, upCol, downCol, step, ph)
	args := make([]any, 0, len(ids)+2)
	args = append(args, from, now)
	for _, id := range ids {
		args = append(args, id)
	}
	rows, err := h.store.DB().Query(q, args...)
	if err != nil {
		log.Printf("[hub] 仪表盘读取全网速率曲线失败: %v", err)
		return nil
	}
	defer rows.Close()

	var out []dashPoint
	for rows.Next() {
		var (
			bk       int64
			up, down float64
		)
		if err := rows.Scan(&bk, &up, &down); err != nil {
			log.Printf("[hub] 仪表盘扫描速率曲线失败: %v", err)
			return nil
		}
		out = append(out, dashPoint{Ts: bk, Up: int64(up + 0.5), Down: int64(down + 0.5)})
	}
	if err := rows.Err(); err != nil {
		log.Printf("[hub] 仪表盘遍历速率曲线失败: %v", err)
	}
	return out
}

// dashResPoints 取全网的 CPU / 内存平均使用率曲线，窗口与分桶同 dashNetPoints。
//
// 为什么不是 SUM（速率那条就是这么合的）：占用率**不可加** ——
// 两台各 50% 的机器相加没有意义。先按节点取平均再跨节点平均，
// 得到的是"一台普通小鸡这一刻的占用"，节点多少都不会把它冲高。
//
// 内存占比在 Go 里现算（mem_used / memTotal）：rollup 层只有
// mem_used_avg 没有 mem_total，而各机器内存总量差着量级，
// 用「已用字节的平均」会被大内存机器带偏，占比才是可横向比较的量。
// memTotals 缺某个节点时该节点按 0% 处理 —— 宁可少算不可虚构。
func (h *Hub) dashResPoints(ids []string, win rangeWindow, memTotals map[string]int64) []dashResPoint {
	if len(ids) == 0 {
		return nil
	}
	now := time.Now().UnixMilli()
	from := now - win.dur.Milliseconds()
	table, tsCol, _, _, cpuCol, memCol := dashSource(win.dur)
	ph := dashPlaceholders(len(ids))
	step := (win.dur.Milliseconds() + dashMaxPoints - 1) / dashMaxPoints
	if step < 1 {
		step = 1
	}

	// b 同速率曲线：必须是毫秒时间戳，不是桶序号（时段说明按 UnixMilli 格式化）。
	q := fmt.Sprintf(`SELECT (%[2]s / %[5]d) * %[5]d AS b, node_id, AVG(%[3]s), AVG(%[4]s)
FROM %[1]s WHERE %[2]s >= ? AND %[2]s <= ? AND node_id IN (%[6]s)
GROUP BY b, node_id ORDER BY b`,
		table, tsCol, cpuCol, memCol, step, ph)
	args := make([]any, 0, len(ids)+2)
	args = append(args, from, now)
	for _, id := range ids {
		args = append(args, id)
	}
	rows, err := h.store.DB().Query(q, args...)
	if err != nil {
		log.Printf("[hub] 仪表盘读取占用率曲线失败: %v", err)
		return nil
	}
	defer rows.Close()

	type acc struct {
		cpu, mem float64
		n        int
	}
	sums := make(map[int64]*acc)
	var buckets []int64
	for rows.Next() {
		var (
			bk      int64
			node    string
			cpu     float64
			memUsed float64
		)
		if err := rows.Scan(&bk, &node, &cpu, &memUsed); err != nil {
			log.Printf("[hub] 仪表盘扫描占用率曲线失败: %v", err)
			return nil
		}
		s, seen := sums[bk]
		if !seen {
			s = &acc{}
			sums[bk] = s
			buckets = append(buckets, bk)
		}
		var memPct float64
		if total := memTotals[node]; total > 0 {
			memPct = memUsed * 100 / float64(total)
		}
		s.cpu += cpu
		s.mem += memPct
		s.n++
	}
	if err := rows.Err(); err != nil {
		log.Printf("[hub] 仪表盘遍历占用率曲线失败: %v", err)
	}

	// ORDER BY b 保证 buckets 升序，直接按顺序输出即可。
	out := make([]dashResPoint, 0, len(buckets))
	for _, bk := range buckets {
		s := sums[bk]
		if s.n <= 0 {
			continue
		}
		out = append(out, dashResPoint{Ts: bk, CPU: s.cpu / float64(s.n), Mem: s.mem / float64(s.n)})
	}
	return out
}

// dashPlaceholders 生成 n 个 ? 占位符，用于 node_id IN (...) 这类查询。
func dashPlaceholders(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

// dashSpanPrefix 把时间窗 key 映射成时段说明的前缀。
// 文案从 rangeOptions 的 label 拼出来 —— 按钮上写什么，
// 说明里就是什么，两处永远对得上。
func dashSpanPrefix(key string) string {
	for _, opt := range rangeOptions {
		if opt.Key == key {
			return "近 " + opt.Label
		}
	}
	return "近 1 小时"
}

func (h *Hub) buildDashboard(win rangeWindow, cards []nodeCard, today, month map[string][2]int64) dashboardData {
	data := dashboardData{Range: win.key, RangeOpts: rangeOptions}
	ids := make([]string, 0, len(cards))
	memTotals := make(map[string]int64, len(cards))
	for _, c := range cards {
		ids = append(ids, c.ID)
		memTotals[c.ID] = c.MemTotal
		if m := c.Latest; m != nil {
			if m.Mem.Total > 0 {
				memTotals[c.ID] = m.Mem.Total
			}
			data.TotalUp += m.Net.TotalUp
			data.TotalDown += m.Net.TotalDown
			if c.Online {
				data.NetUp += m.Net.Up
				data.NetDown += m.Net.Down
			}
		}
		data.TodayUp += today[c.ID][0]
		data.TodayDown += today[c.ID][1]
		data.MonthUp += month[c.ID][0]
		data.MonthDown += month[c.ID][1]
	}
	data.TotalTraffic = data.TotalUp + data.TotalDown
	data.TodayTotal = data.TodayUp + data.TodayDown
	data.MonthTotal = data.MonthUp + data.MonthDown

	data.Points = h.dashNetPoints(ids, win)
	for _, p := range data.Points {
		if p.Up > data.PeakUp {
			data.PeakUp = p.Up
		}
		if p.Down > data.PeakDown {
			data.PeakDown = p.Down
		}
	}
	// 时段与刻度：曲线覆盖的实际时间范围 + 纵轴上限（峰值的较大者）。
	// 跨度超过两天只写日期（07-02），短窗才写时刻（14:05）。
	if n := len(data.Points); n > 0 {
		layout := "15:04"
		if win.dur >= 48*time.Hour {
			layout = "01-02"
		}
		from := time.UnixMilli(data.Points[0].Ts).Format(layout)
		to := time.UnixMilli(data.Points[n-1].Ts).Format(layout)
		data.SpanLabel = dashSpanPrefix(win.key) + " · " + from + "–" + to
	}
	data.ScaleMax = data.PeakUp
	if data.PeakDown > data.ScaleMax {
		data.ScaleMax = data.PeakDown
	}
	data.ScaleMid = data.ScaleMax / 2

	// CPU / 内存平均使用率：和速率曲线同一个窗口，图例上的均值按整段算。
	data.ResPoints = h.dashResPoints(ids, win, memTotals)
	if n := len(data.ResPoints); n > 0 {
		var sumCPU, sumMem float64
		for _, p := range data.ResPoints {
			sumCPU += p.CPU
			sumMem += p.Mem
		}
		data.ResAvgCPU = sumCPU / float64(n)
		data.ResAvgMem = sumMem / float64(n)
	}

	return data
}

// ratePointJSON 是喂给前端画波动图的点（字段名压到最短）。
type ratePointJSON struct {
	Ts   int64 `json:"t"`
	Up   int64 `json:"up"`
	Down int64 `json:"down"`
}

// ratePointsJSON 把仪表盘的点转成前端格式。
func ratePointsJSON(pts []dashPoint) []ratePointJSON {
	out := make([]ratePointJSON, 0, len(pts))
	for _, p := range pts {
		out = append(out, ratePointJSON{Ts: p.Ts, Up: p.Up, Down: p.Down})
	}
	return out
}

// resPointJSON 是喂给前端画占用率图的点（字段名同样压到最短）。
type resPointJSON struct {
	Ts  int64   `json:"t"`
	CPU float64 `json:"cpu"`
	Mem float64 `json:"mem"`
}

// resPointsJSON 把占用率点转成前端格式。
func resPointsJSON(pts []dashResPoint) []resPointJSON {
	out := make([]resPointJSON, 0, len(pts))
	for _, p := range pts {
		out = append(out, resPointJSON{Ts: p.Ts, CPU: p.CPU, Mem: p.Mem})
	}
	return out
}
