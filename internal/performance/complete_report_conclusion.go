package performance

import (
	"fmt"
	"net/netip"
	"strings"
)

func completeConclusion(b *strings.Builder, input CompleteReport, columns []completeColumn, passed bool) {
	b.WriteString("## 1. 综合结论\n\n**按参考报告列出的数值建议阈值：")
	if passed {
		b.WriteString("整体通过。**\n\n")
	} else {
		b.WriteString("不能判定整体通过。**\n\n")
	}
	labels := completeSummaryDeviceLabels(columns)
	var startup []string
	seen := map[string]bool{}
	allBelow, allWithin, missing, failed := true, true, false, false
	for _, c := range columns {
		serial := c.device.Serial
		if seen[serial] {
			continue
		}
		seen[serial] = true
		groups := completeColdGroups(input.StartupGroups, serial)
		if len(groups) == 0 {
			startup = append(startup, labels[serial]+" 为 N/A（未选择冷启动记录）")
			missing = true
		}
		for i, group := range groups {
			label := labels[serial]
			if len(groups) > 1 {
				label += fmt.Sprintf("（启动条件 %d）", i+1)
			}
			primary, source := completeStartupPrimaryValues(group)
			s := metricStats(primary)
			if s.Count == 0 {
				startup = append(startup, label+" 为 N/A（缺少有效手动计时）")
				missing = true
			} else {
				suffix := ""
				if source == "total" {
					suffix = "（TotalTime）"
				}
				value := fmt.Sprintf("%s 为 **%.2f** ms%s", label, s.Mean, suffix)
				if s.Mean > input.StartupThresholdMS {
					value += "（超过参考值）"
				}
				startup = append(startup, value)
				allBelow = allBelow && s.Mean < input.StartupThresholdMS
				allWithin = allWithin && s.Mean <= input.StartupThresholdMS
			}
			for _, run := range group.Runs {
				failed = failed || !run.Success
			}
		}
	}
	fmt.Fprintf(b, "- 冷启动到完全可操作平均耗时：%s", strings.Join(startup, "、"))
	switch {
	case !missing && allBelow:
		fmt.Fprintf(b, "，均低于 %g ms 参考值", input.StartupThresholdMS)
	case !missing && allWithin:
		fmt.Fprintf(b, "，均不高于 %g ms 参考值", input.StartupThresholdMS)
	default:
		fmt.Fprintf(b, "；参考值为 <= %g ms", input.StartupThresholdMS)
	}
	if missing {
		b.WriteString("，缺失项不以 TotalTime 替代")
	}
	if failed {
		b.WriteString("；存在启动失败记录，详见第 5 节")
	}
	b.WriteString("。\n")
	var sessions []string
	for i, session := range input.Sessions {
		var devices []completeColumn
		for _, c := range columns {
			if c.batch == i+1 {
				devices = append(devices, c)
			}
		}
		text := completeSessionSummary(session, devices, labels)
		if len(input.Sessions) > 1 {
			text = fmt.Sprintf("批次 %d：%s", i+1, text)
		}
		sessions = append(sessions, text)
	}
	if len(sessions) == 0 {
		sessions = append(sessions, "未选择综合性能结果，采样完成情况为 N/A")
	}
	fmt.Fprintf(b, "- 综合性能：%s；结果按样机分别展示，不取跨机平均", strings.Join(sessions, "；"))
	if len(input.Sessions) > 1 {
		b.WriteString("，不同批次不混算")
	}
	b.WriteString("。\n\n")
}

func completeSessionSummary(session Result, columns []completeColumn, labels map[string]string) string {
	p := session.Protocol
	expected := p.Rounds * len(p.Scenarios)
	clicksPerRound := 0
	for _, scenario := range p.Scenarios {
		if scenario.X >= 0 && scenario.Y >= 0 {
			clicksPerRound++
		}
	}
	plan := fmt.Sprintf("%d 张卡片 × %d 轮交互", len(p.Scenarios), p.Rounds)
	if clicksPerRound != len(p.Scenarios) {
		plan = fmt.Sprintf("%d 个场景（%d 个点击场景）× %d 轮", len(p.Scenarios), clicksPerRound, p.Rounds)
	}
	complete := expected > 0 && len(columns) > 0 && !session.Stopped && len(session.Errors) == 0
	var partial []string
	for _, c := range columns {
		s := c.device.Samples
		complete = complete && c.present && c.device.Rounds == p.Rounds && c.device.ScenariosPerRound == len(p.Scenarios) && s.SampleCount == expected && s.TopCPUPercent.Count == expected && s.PSSKB.Count == expected && s.Threads.Count == expected && s.ForegroundSamples == expected && s.ProcessAliveSamples == expected
		if !c.present {
			partial = append(partial, labels[c.device.Serial]+" 未完成或未采集")
			continue
		}
		partial = append(partial, fmt.Sprintf("%s 已记录 %d 组样本（CPU %d、PSS %d、线程 %d、前台 %d）", labels[c.device.Serial], s.SampleCount, s.TopCPUPercent.Count, s.PSSKB.Count, s.Threads.Count, s.ForegroundSamples))
	}
	if complete {
		clicks := fmt.Sprintf("各 %d 次点击、", clicksPerRound*p.Rounds)
		if clicksPerRound == 0 {
			clicks = "未执行点击，各 "
		}
		return fmt.Sprintf("%d 台均完成 %s，%s%d 组 CPU/PSS/线程/前台样本", len(columns), plan, clicks, expected)
	}
	text := "未能确认全部采样完成"
	if expected > 0 {
		text += "（计划每台 " + plan + fmt.Sprintf("，%d 组样本）", expected)
	}
	if session.Stopped {
		text += "，批次已停止"
	}
	if len(session.Errors) > 0 {
		text += "，存在采集错误"
	}
	return text + "；" + strings.Join(partial, "、")
}

// Short IPv4 suffixes are unambiguous only within one /24 and one device per address.
func completeSummaryDeviceLabels(columns []completeColumn) map[string]string {
	full, short := map[string]string{}, map[string]string{}
	suffixes := map[byte]bool{}
	var subnet [3]byte
	canShorten := true
	for _, c := range columns {
		serial := c.device.Serial
		if _, seen := full[serial]; seen {
			continue
		}
		full[serial] = "`" + markdownInline(strings.ReplaceAll(serial, "\r", " ")) + "`"
		address, err := netip.ParseAddrPort(serial)
		if err != nil || !address.Addr().Is4() {
			canShorten = false
			continue
		}
		ip := address.Addr().As4()
		prefix := [3]byte{ip[0], ip[1], ip[2]}
		if len(short) == 0 {
			subnet = prefix
		}
		canShorten = canShorten && prefix == subnet && !suffixes[ip[3]]
		suffixes[ip[3]] = true
		short[serial] = fmt.Sprintf("`.%d`", ip[3])
	}
	if canShorten {
		return short
	}
	return full
}
