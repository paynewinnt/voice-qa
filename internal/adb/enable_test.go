package adb

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

func TestNormalizeAddress(t *testing.T) {
	host, port, norm, err := NormalizeAddress("192.168.1.200", 5555)
	if err != nil || host != "192.168.1.200" || port != 5555 || norm != "192.168.1.200:5555" {
		t.Fatalf("unexpected normalize result: %q %d %q %v", host, port, norm, err)
	}
	if _, _, _, err := NormalizeAddress("-e", 5555); err == nil {
		t.Fatal("expected option-like host to fail")
	}
	if _, _, _, err := NormalizeAddress("192.168.1.1:99999", 5555); err == nil {
		t.Fatal("expected out-of-range port to fail")
	}
}

func TestParseWirelessPairEndpoints(t *testing.T) {
	raw := strings.Join([]string{
		"List of discovered mdns services",
		"adb-speaker-a\t_adb-tls-connect._tcp.\t192.168.1.60:41235",
		"adb-phone-b\t_adb-tls-pairing._tcp.\t192.168.1.50:37123",
		"adb-phone-b\t_adb-tls-connect._tcp.\t192.168.1.50:42891",
	}, "\n")

	endpoints := parseWirelessPairEndpoints(raw)
	if len(endpoints) != 2 {
		t.Fatalf("expected 2 endpoints, got %d: %+v", len(endpoints), endpoints)
	}
	if endpoints[0].IP != "192.168.1.50" || endpoints[0].PairAddress != "192.168.1.50:37123" || endpoints[0].ConnectAddress != "192.168.1.50:42891" {
		t.Fatalf("expected pairing endpoint prioritized first, got %+v", endpoints[0])
	}
	if endpoints[1].IP != "192.168.1.60" || endpoints[1].PairAddress != "" || endpoints[1].ConnectAddress != "192.168.1.60:41235" {
		t.Fatalf("unexpected connect-only endpoint: %+v", endpoints[1])
	}
}

func TestPairWirelessADB(t *testing.T) {
	res := pairWirelessADB(context.Background(), "192.168.1.50", "123456", "", nil, nil)
	if res.Success || !strings.Contains(res.Message, "配对端口") {
		t.Fatalf("expected missing pairing port error, got %+v", res)
	}

	res = pairWirelessADB(context.Background(), "192.168.1.50:37123", "-bad", "", nil, nil)
	if res.Success || !strings.Contains(res.Message, "配对码") {
		t.Fatalf("expected invalid pairing code error, got %+v", res)
	}

	var pairedArgs []string
	var connectedAddr string
	run := func(ctx context.Context, args ...string) (string, error) {
		pairedArgs = append([]string(nil), args...)
		return "Successfully paired to 192.168.1.50:37123 [guid=adb-test]", nil
	}
	connect := func(ctx context.Context, addr string) (string, error) {
		connectedAddr = addr
		return "已连接到 " + addr, nil
	}
	res = pairWirelessADB(context.Background(), "192.168.1.50:37123", "654321", "41235", run, connect)
	if !res.Success || !res.Paired || !res.Connected || connectedAddr != "192.168.1.50:41235" {
		t.Fatalf("unexpected pair+connect result: %+v (connectedAddr=%q)", res, connectedAddr)
	}
	if strings.Join(pairedArgs, " ") != "pair 192.168.1.50:37123 654321" {
		t.Fatalf("unexpected pair args: %v", pairedArgs)
	}
}

func TestWaitAndConnectADB(t *testing.T) {
	polls := 0
	probe := func(ctx context.Context, addr string) bool {
		polls++
		return polls >= 3
	}
	connectCalls := 0
	connect := func(ctx context.Context, addr string) (string, error) {
		connectCalls++
		if connectCalls == 1 {
			return "", errors.New("设备未授权 unauthorized")
		}
		return "已连接到 " + addr, nil
	}
	var phases []string
	res := waitAndConnectADB(context.Background(), "192.168.1.200", 5*time.Second, 5*time.Millisecond, probe, connect, func(p WaitConnectProgress) {
		phases = append(phases, p.Phase)
	})
	if !res.Success || res.Address != "192.168.1.200:5555" || res.Attempts != 4 {
		t.Fatalf("unexpected wait result: %+v", res)
	}
	joined := strings.Join(phases, ",")
	if !strings.Contains(joined, "waiting-port") || !strings.Contains(joined, "authorizing") || !strings.HasSuffix(joined, "connected") {
		t.Fatalf("unexpected phases: %s", joined)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	canceled := waitAndConnectADB(ctx, "192.168.1.200", 5*time.Second, 5*time.Millisecond, probe, connect, nil)
	if !canceled.Canceled || canceled.Success {
		t.Fatalf("expected canceled wait result, got %+v", canceled)
	}

	neverOpen := func(ctx context.Context, addr string) bool { return false }
	timedOut := waitAndConnectADB(context.Background(), "192.168.1.200", 30*time.Millisecond, 5*time.Millisecond, neverOpen, connect, nil)
	if !timedOut.TimedOut || timedOut.Success || timedOut.Canceled {
		t.Fatalf("expected timeout result, got %+v", timedOut)
	}
}

func TestLiveDeviceSmoke(t *testing.T) {
	target := strings.TrimSpace(os.Getenv("VOICE_QA_LIVE_ADB_TARGET"))
	if target == "" {
		t.Skip("set VOICE_QA_LIVE_ADB_TARGET to run live device smoke test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	waitRes := WaitAndConnectContext(ctx, target, 15*time.Second, nil)
	if !waitRes.Success {
		t.Fatalf("WaitAndConnectContext(%s) failed: %+v", target, waitRes)
	}
	t.Logf("WaitAndConnect: %+v", waitRes)
}
