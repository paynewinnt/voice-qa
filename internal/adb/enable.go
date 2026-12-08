package adb

import (
	"context"
	"errors"
	"fmt"
	"net"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	defaultWirelessADBPort    = 5555
	defaultWaitConnectTimeout = 120 * time.Second
	minWaitConnectTimeout     = 5 * time.Second
	maxWaitConnectTimeout     = 10 * time.Minute
	defaultWaitPollInterval   = 1500 * time.Millisecond
)

var pairingCodePattern = regexp.MustCompile(`^[0-9A-Za-z]{4,32}$`)

// PairResult 描述 Android 11+ 无线调试配对（及可选连接）结果
type PairResult struct {
	Success        bool   `json:"success"`
	Paired         bool   `json:"paired"`
	Connected      bool   `json:"connected"`
	PairAddress    string `json:"pairAddress"`
	ConnectAddress string `json:"connectAddress,omitempty"`
	Message        string `json:"message"`
}

// WirelessPairEndpoint 描述通过 mDNS 发现的 Android 11+ 无线配对与调试端点
type WirelessPairEndpoint struct {
	IP             string `json:"ip"`
	Name           string `json:"name,omitempty"`
	PairAddress    string `json:"pairAddress,omitempty"`
	ConnectAddress string `json:"connectAddress,omitempty"`
}

// WaitConnectProgress 描述等待端口开放并自动连接的实时进度
type WaitConnectProgress struct {
	Address    string `json:"address"`
	Phase      string `json:"phase"` // waiting-port / connecting / authorizing / connected / canceled / timeout
	Attempts   int    `json:"attempts"`
	ElapsedSec int    `json:"elapsedSec"`
	TimeoutSec int    `json:"timeoutSec"`
	PortOpen   bool   `json:"portOpen"`
	Message    string `json:"message"`
}

// WaitConnectResult 描述等待设备开启 ADB 并自动连接的最终结果
type WaitConnectResult struct {
	Success    bool   `json:"success"`
	Canceled   bool   `json:"canceled,omitempty"`
	TimedOut   bool   `json:"timedOut,omitempty"`
	Address    string `json:"address"`
	Attempts   int    `json:"attempts"`
	ElapsedSec int    `json:"elapsedSec"`
	Message    string `json:"message"`
}

type adbRunFunc func(ctx context.Context, args ...string) (string, error)
type tcpProbeFunc func(ctx context.Context, address string) bool

func runADBCommand(ctx context.Context, args ...string) (string, error) {
	cmd := CommandContext(ctx, args...)
	HideWindow(cmd)
	cmd.WaitDelay = time.Second
	output, err := cmd.CombinedOutput()
	if err != nil && ctx.Err() != nil {
		err = ctx.Err()
	}
	return strings.TrimSpace(string(output)), err
}

func probeTCPPort(ctx context.Context, address string) bool {
	dialer := &net.Dialer{Timeout: 1200 * time.Millisecond}
	conn, err := dialer.DialContext(ctx, "tcp", address)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// NormalizeAddress 校验并规范化设备地址，支持裸 IP/主机名（使用 defaultPort）或 host:port
func NormalizeAddress(address string, defaultPort int) (string, int, string, error) {
	raw := strings.TrimSpace(address)
	if raw == "" {
		return "", 0, "", fmt.Errorf("请输入有效的设备 IP 或主机名")
	}
	if defaultPort <= 0 {
		defaultPort = defaultWirelessADBPort
	}
	candidate := raw
	if net.ParseIP(candidate) != nil || !strings.Contains(candidate, ":") {
		candidate = net.JoinHostPort(candidate, strconv.Itoa(defaultPort))
	}
	host, portText, err := net.SplitHostPort(candidate)
	if err != nil {
		return "", 0, "", fmt.Errorf("请输入有效的设备 IP/主机名及端口")
	}
	port, portErr := strconv.Atoi(portText)
	if host == "" || strings.HasPrefix(host, "-") || strings.ContainsAny(host, " \r\n\t/") || portErr != nil || port < 1 || port > 65535 {
		return "", 0, "", fmt.Errorf("请输入有效的设备 IP/主机名及端口")
	}
	return host, port, net.JoinHostPort(host, strconv.Itoa(port)), nil
}

// DiscoverWirelessPairEndpointsContext 通过 `adb mdns services` 自动发现无线调试配对端口与调试端口
func DiscoverWirelessPairEndpointsContext(ctx context.Context) ([]WirelessPairEndpoint, error) {
	return discoverWirelessPairEndpoints(ctx, readADBMdns)
}

func discoverWirelessPairEndpoints(parent context.Context, readMdns func(context.Context) (string, error)) ([]WirelessPairEndpoint, error) {
	output, err := readMdns(parent)
	if err != nil {
		return nil, fmt.Errorf("读取无线调试 mDNS 服务失败：%w", err)
	}
	return parseWirelessPairEndpoints(output), nil
}

func parseWirelessPairEndpoints(output string) []WirelessPairEndpoint {
	byIP := make(map[string]*WirelessPairEndpoint)
	for _, dev := range parseADBMdns(output) {
		ep, ok := byIP[dev.IP]
		if !ok {
			ep = &WirelessPairEndpoint{IP: dev.IP, Name: dev.Name}
			byIP[dev.IP] = ep
		}
		if ep.Name == "" && dev.Name != "" {
			ep.Name = dev.Name
		}
		switch dev.State {
		case "pairing":
			ep.PairAddress = net.JoinHostPort(dev.IP, strconv.Itoa(dev.Port))
		case "advertised":
			if dev.Address != "" {
				ep.ConnectAddress = dev.Address
			} else if dev.Port > 0 {
				ep.ConnectAddress = net.JoinHostPort(dev.IP, strconv.Itoa(dev.Port))
			}
		}
	}
	var result []WirelessPairEndpoint
	for _, ep := range byIP {
		if ep.PairAddress == "" && ep.ConnectAddress == "" {
			continue
		}
		result = append(result, *ep)
	}
	sort.Slice(result, func(i, j int) bool {
		// 优先把正在广播配对端口的设备排在前面
		if (result[i].PairAddress != "") != (result[j].PairAddress != "") {
			return result[i].PairAddress != ""
		}
		return result[i].IP < result[j].IP
	})
	return result
}

// PairContext 执行 Android 11+ 无线调试配对（adb pair），可选配对后自动连接调试端口
func PairContext(ctx context.Context, pairAddress, pairingCode, connectAddress string) PairResult {
	return pairWirelessADB(ctx, pairAddress, pairingCode, connectAddress, runADBCommand, ConnectContext)
}

func pairWirelessADB(
	parent context.Context,
	pairAddress string,
	pairingCode string,
	connectAddress string,
	run adbRunFunc,
	connect func(context.Context, string) (string, error),
) PairResult {
	pairAddress = strings.TrimSpace(pairAddress)
	pairingCode = strings.TrimSpace(pairingCode)
	connectAddress = strings.TrimSpace(connectAddress)

	result := PairResult{PairAddress: pairAddress}
	pairHost, pairPortText, err := net.SplitHostPort(pairAddress)
	pairPort, portErr := strconv.Atoi(pairPortText)
	if err != nil || pairHost == "" || strings.HasPrefix(pairHost, "-") || strings.ContainsAny(pairHost, " \r\n\t/") || portErr != nil || pairPort < 1 || pairPort > 65535 {
		result.Message = "请输入有效的配对地址，格式为 IP:配对端口（如 192.168.1.50:37123）"
		return result
	}
	normalizedPair := net.JoinHostPort(pairHost, strconv.Itoa(pairPort))
	result.PairAddress = normalizedPair

	if !pairingCodePattern.MatchString(pairingCode) {
		result.Message = "请输入有效的无线调试配对码（通常为 6 位数字）"
		return result
	}

	resolvedConnect := ""
	if connectAddress != "" {
		if onlyPort, err := strconv.Atoi(connectAddress); err == nil && onlyPort >= 1 && onlyPort <= 65535 {
			resolvedConnect = net.JoinHostPort(pairHost, strconv.Itoa(onlyPort))
		} else {
			_, _, norm, normErr := NormalizeAddress(connectAddress, defaultWirelessADBPort)
			if normErr != nil {
				result.Message = "调试连接地址格式无效，请填写 IP:调试端口 或仅填写调试端口号"
				return result
			}
			resolvedConnect = norm
		}
		result.ConnectAddress = resolvedConnect
	}

	ctx, cancel := context.WithTimeout(parent, 15*time.Second)
	defer cancel()
	output, pairErr := run(ctx, "pair", normalizedPair, pairingCode)
	if pairErr != nil {
		if errors.Is(pairErr, context.Canceled) {
			result.Message = "已取消无线调试配对"
			return result
		}
		result.Message = fmt.Sprintf("无线调试配对失败：%s", firstNonEmpty(output, pairErr.Error()))
		return result
	}
	if !strings.Contains(strings.ToLower(output), "successfully paired") {
		result.Message = fmt.Sprintf("无线调试配对未成功：%s", firstNonEmpty(output, "请检查配对地址与配对码是否过期"))
		return result
	}

	result.Paired = true
	if resolvedConnect == "" {
		result.Success = true
		result.Message = fmt.Sprintf("已成功配对 %s；接下来可在“设备连接”中输入设备屏幕显示的 IP:调试端口 完成连接", normalizedPair)
		return result
	}

	msg, connErr := connect(parent, resolvedConnect)
	if connErr != nil {
		result.Success = true
		result.Connected = false
		result.Message = fmt.Sprintf("已配对 %s，但连接 %s 失败：%v", normalizedPair, resolvedConnect, connErr)
		return result
	}
	result.Success = true
	result.Connected = true
	result.Message = fmt.Sprintf("配对并连接成功：%s（%s）", resolvedConnect, msg)
	return result
}

// WaitAndConnectContext 持续探测目标地址 ADB 端口，一旦开放即自动执行 adb connect
func WaitAndConnectContext(
	ctx context.Context,
	address string,
	timeout time.Duration,
	onProgress func(WaitConnectProgress),
) WaitConnectResult {
	if timeout <= 0 {
		timeout = defaultWaitConnectTimeout
	}
	if timeout < minWaitConnectTimeout {
		timeout = minWaitConnectTimeout
	}
	if timeout > maxWaitConnectTimeout {
		timeout = maxWaitConnectTimeout
	}
	return waitAndConnectADB(ctx, address, timeout, defaultWaitPollInterval, probeTCPPort, ConnectContext, onProgress)
}

func waitAndConnectADB(
	parent context.Context,
	address string,
	timeout time.Duration,
	pollInterval time.Duration,
	probe tcpProbeFunc,
	connect func(context.Context, string) (string, error),
	onProgress func(WaitConnectProgress),
) WaitConnectResult {
	_, _, normalized, err := NormalizeAddress(address, defaultWirelessADBPort)
	if err != nil {
		return WaitConnectResult{Address: strings.TrimSpace(address), Message: err.Error()}
	}
	if timeout <= 0 {
		timeout = defaultWaitConnectTimeout
	}
	if timeout > maxWaitConnectTimeout {
		timeout = maxWaitConnectTimeout
	}
	if pollInterval <= 0 {
		pollInterval = defaultWaitPollInterval
	}

	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()

	startedAt := time.Now()
	timeoutSec := int(timeout / time.Second)
	emit := func(phase string, attempts int, portOpen bool, message string) {
		if onProgress == nil {
			return
		}
		onProgress(WaitConnectProgress{
			Address:    normalized,
			Phase:      phase,
			Attempts:   attempts,
			ElapsedSec: int(time.Since(startedAt) / time.Second),
			TimeoutSec: timeoutSec,
			PortOpen:   portOpen,
			Message:    message,
		})
	}

	attempts := 0
	var lastConnectErr error
	for {
		if ctx.Err() != nil {
			elapsed := int(time.Since(startedAt) / time.Second)
			if errors.Is(parent.Err(), context.Canceled) {
				emit("canceled", attempts, false, "已停止等待设备开启 ADB")
				return WaitConnectResult{
					Canceled:   true,
					Address:    normalized,
					Attempts:   attempts,
					ElapsedSec: elapsed,
					Message:    "已停止等待设备开启 ADB",
				}
			}
			msg := fmt.Sprintf("等待 %s 开启 ADB 超时（%d 秒，共探测 %d 次）；请确认设备已完成开启操作并与本机处于同一局域网", normalized, timeoutSec, attempts)
			if lastConnectErr != nil {
				msg = fmt.Sprintf("端口已开放但 %d 秒内未能完成连接：%v", timeoutSec, lastConnectErr)
			}
			emit("timeout", attempts, lastConnectErr != nil, msg)
			return WaitConnectResult{
				TimedOut:   true,
				Address:    normalized,
				Attempts:   attempts,
				ElapsedSec: elapsed,
				Message:    msg,
			}
		}

		attempts++
		elapsed := int(time.Since(startedAt) / time.Second)
		emit("waiting-port", attempts, false, fmt.Sprintf("正在等待 %s 开放端口（已等待 %ds / %ds，第 %d 次探测）...", normalized, elapsed, timeoutSec, attempts))

		if probe(ctx, normalized) {
			emit("connecting", attempts, true, fmt.Sprintf("检测到 %s 端口已开放，正在执行 adb connect...", normalized))
			msg, connErr := connect(ctx, normalized)
			if connErr == nil {
				doneElapsed := int(time.Since(startedAt) / time.Second)
				finalMsg := fmt.Sprintf("%s（等待 %ds 后自动连接成功）", msg, doneElapsed)
				emit("connected", attempts, true, finalMsg)
				return WaitConnectResult{
					Success:    true,
					Address:    normalized,
					Attempts:   attempts,
					ElapsedSec: doneElapsed,
					Message:    finalMsg,
				}
			}
			lastConnectErr = connErr
			if errors.Is(parent.Err(), context.Canceled) {
				continue
			}
			lower := strings.ToLower(connErr.Error())
			if strings.Contains(lower, "unauthorized") || strings.Contains(connErr.Error(), "授权") {
				emit("authorizing", attempts, true, fmt.Sprintf("端口已开放，请在设备上确认调试授权（%v）...", connErr))
			} else {
				emit("connecting", attempts, true, fmt.Sprintf("端口已开放，连接重试中：%v", connErr))
			}
		}

		if !sleepWithContext(ctx, pollInterval) {
			continue
		}
	}
}

func sleepWithContext(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}
