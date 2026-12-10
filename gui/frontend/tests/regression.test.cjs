const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');
const { test } = require('node:test');

const html = fs.readFileSync(path.join(__dirname, '../dist/index.html'), 'utf8');
const scripts = [...html.matchAll(/<script\b[^>]*>([\s\S]*?)<\/script>/gi)].map(match => match[1]);

function loadApp() {
    const elements = new Map();
    function element(id) {
        if (!elements.has(id)) elements.set(id, {
            value: '', checked: false, disabled: false, hidden: false, textContent: '', innerHTML: '', style: {},
            classList: { add() {}, remove() {}, toggle() {}, contains() { return false; } },
            appendChild() {}, append() {}, replaceChildren() {}, addEventListener() {}, setAttribute() {}, focus() {}
        });
        return elements.get(id);
    }
    const events = new Map();
    const window = { go: { main: { App: {} } }, runtime: { EventsOn(name, handler) { events.set(name, handler); } } };
    const context = vm.createContext({
        window, console, setTimeout, clearTimeout, localStorage: { getItem() { return null; } },
        document: {
            body: { classList: { add() {}, remove() {} } },
            getElementById: element,
            querySelectorAll() { return []; },
            addEventListener() {},
            createElement: () => element(Symbol()),
            createTextNode: text => ({ textContent: String(text) })
        }
    });
    scripts.forEach(script => new vm.Script(script).runInContext(context));
    return { context, element, events, window, run: script => vm.runInContext(script, context) };
}

test('complete report snapshots selected startup records and multiple performance batches', async () => {
    const app = loadApp();
    const calls = [];
    let finish;
    app.window.go.main.App.GenerateCompletePerformanceReport = request => {
        calls.push(JSON.parse(JSON.stringify(request)));
        return new Promise(resolve => { finish = resolve; });
    };
    app.element('perfCompleteTitle').value = 'AI问答性能测试报告';
    app.element('perfCompleteThreshold').value = '5000';
    app.run(`perfRecords = [{resultDir:'/start-a'},{resultDir:'/start-b'},{resultDir:'/excluded',selected:false}];
        perfRememberCompleteSource({resultDir:'/run-a',protocol:{package:'com.example.app',devices:['a','b'],createdAt:'time-a'}});
        perfRememberCompleteSource({resultDir:'/run-b',protocol:{package:'com.example.app',devices:['c'],createdAt:'time-b'}});
        perfRememberCompleteSource({resultDir:'/run-a',protocol:{package:'com.example.app',devices:['a','b'],createdAt:'time-a'}});`);
    assert.equal(app.run('perfCompleteSources.length'), 2);
    const exporting = app.run('perfGenerateCompleteReport()');
    await app.run('perfGenerateCompleteReport()');
    assert.equal(calls.length, 1);
    assert.deepEqual(calls[0], {title:'AI问答性能测试报告', startupThresholdMs:5000, startupResultDirs:['/start-a','/start-b'], performanceResultDirs:['/run-a','/run-b']});
    assert.equal(app.element('perfCompleteGenerateBtn').disabled, true);
    app.run('perfRecords = []; perfCompleteSources[0].selected = false;');
    finish({success:true,resultDir:'/report',reportFile:'/report/完整报告.md'});
    await exporting;
    assert.equal(app.run('perfCompleteBusy'), false);
    assert.equal(app.element('perfCompleteOpenBtn').disabled, false);
    assert.match(app.element('perfCompleteStatus').textContent, /完整报告.md/);
    assert.deepEqual(calls[0].startupResultDirs, ['/start-a','/start-b']);
});

test('complete report blocks active sampling and restores controls after errors', async () => {
    const app = loadApp();
    let calls = 0;
    app.window.go.main.App.GenerateCompletePerformanceReport = async () => { calls++; throw Error('missing evidence'); };
    app.run('perfRecords = [{resultDir:"/start"}]; perfTimerRunning = true; perfSyncCompleteReportState();');
    assert.equal(app.element('perfCompleteGenerateBtn').disabled, true);
    await app.run('perfGenerateCompleteReport()');
    assert.equal(calls, 0);
    app.run('perfTimerRunning = false;');
    app.element('perfCompleteThreshold').value = '-1';
    await app.run('perfGenerateCompleteReport()');
    assert.equal(calls, 0);
    app.element('perfCompleteThreshold').value = '5000';
    await app.run('perfGenerateCompleteReport()');
    assert.equal(calls, 1);
    assert.equal(app.run('perfCompleteBusy'), false);
    assert.equal(app.element('perfCompleteGenerateBtn').disabled, false);
    assert.match(app.element('perfCompleteStatus').textContent, /missing evidence/);
});

test('manual metrics exclude automatic and failed captures', () => {
    const app = loadApp();
    for (const reason of ['batch', 'timeout', '']) {
        assert.equal(app.run(`perfRecordFromRun({success:true, stopReason:${JSON.stringify(reason)}, manualDurationMs:30000}).duration`), 0);
    }
    assert.equal(app.run('perfRecordFromRun({success:false, stopReason:"manual", manualDurationMs:30000}).duration'), 0);
    assert.equal(app.run('perfRecordFromRun({success:true, stopReason:"manual", manualDurationMs:15000}).duration'), 15000);
});

test('record selection and averages stay within launch groups', () => {
    const app = loadApp();
    app.element('perfStatsTotal').checked = true;
    app.element('perfStatsManual').checked = true;
    app.run(`perfRecords = [
        {serial:'one', resultDir:'/one', success:true, stopReason:'manual', totalTimeMs:1000, manualDurationMs:10000},
        {serial:'two', resultDir:'/two', success:true, stopReason:'manual', totalTimeMs:9000, manualDurationMs:90000}
    ].map(perfRecordFromRun); perfCalcStats();`);
    const stats = app.element('perfStatsText').innerHTML;
    assert.match(stats, /分为 <b>2<\/b> 组/);
    assert.match(stats, /1000\.00/);
    assert.match(stats, /9000\.00/);
    assert.doesNotMatch(stats, /5000\.00/);
    app.run('perfSelectRecord(0, false)');
    assert.deepEqual(JSON.parse(app.run('JSON.stringify(perfReportResultDirs())')), ['/two']);
    assert.equal(app.element('perfSelectAllRecords').indeterminate, true);
    app.run('perfSelectAllRecords(false)');
    assert.equal(app.element('perfAggregateReportBtn').disabled, true);
    const canonical = app.run(`perfRecordGroupKey({packageName:'com.example', component:'com.example/com.example.Main'})`);
    for (const component of ['com.example/.Main', 'com.example/Main']) {
        assert.equal(app.run(`perfRecordGroupKey({packageName:'com.example', component:${JSON.stringify(component)}})`), canonical);
    }
});

test('sparse samples cannot pass in the GUI', () => {
    const app = loadApp();
    app.run(`testDevice = {
        initialPid:1, finalPid:1,
        samples: {sampleCount:4, topCpuPercent:{count:4, mean:0, max:0}, pssKb:{count:4, mean:10240}, processAliveSamples:4, foregroundSamples:4},
        gfxinfo: {available:true, jankyPercent:0, p90Ms:16}
    }; testThresholds = {cpuAveragePercent:50, cpuPeakPercent:120, pssAverageMb:120, jankyFramesPercent:20, frameP90Ms:24};`);
    assert.equal(app.run('perfOverallDevicePassed(testDevice, testThresholds)'), true);
    assert.equal(app.run('testDevice.samples.topCpuPercent.count = 1; perfOverallDevicePassed(testDevice, testThresholds)'), false);
    assert.equal(app.run('testDevice.samples.topCpuPercent.count = 4; testDevice.gfxinfo.available = false; perfOverallDevicePassed(testDevice, testThresholds)'), false);
    assert.equal(app.run('testDevice.gfxinfo.available = true; testDevice.rounds = 4; testDevice.scenariosPerRound = 12; perfOverallDevicePassed(testDevice, testThresholds)'), false);
});

test('verification disables startup actions and delayed timeout cannot stop a new session', () => {
    const app = loadApp();
    app.run('perfVerifyRunning = true; perfSyncTimerControl();');
    assert.equal(app.element('perfTimerToggleBtn').disabled, true);
    assert.equal(app.element('perfBatchBtn').disabled, true);
    app.run(`initEventListeners(); perfVerifyRunning = false; perfTimerRunning = true;
        perfTimerAction = 'start'; perfCurrentLaunch = null; perfRecords = [{resultDir:'/old'}];`);
    app.events.get('perfetto-timeout')({resultDir: '/old'});
    assert.equal(app.run('perfTimerRunning'), true);
});

test('manual stop displays the backend duration, including timeout race results', async () => {
    for (const reason of ['manual', 'timeout']) {
        const app = loadApp();
        app.window.go.main.App.PerfStopLaunchTrace = async () => ({success:true, reason, resultDir:'/current', run:{success:true, stopReason:reason, manualDurationMs:reason === 'manual' ? 12345 : 0, resultDir:'/current'}});
        app.run('perfTimerRunning = true; perfCurrentLaunch = {resultDir:"/current"};');
        await app.run('perfStopTimer()');
        assert.equal(app.run('perfRecords.length'), 1);
        assert.equal(app.run('perfRecords[0].duration'), reason === 'manual' ? 12345 : 0);
        assert.equal(app.run('perfTimerRunning'), false);
    }
});

test('APK install freezes targets and files, blocks duplicate requests, and shows stages', async () => {
    const app = loadApp();
    const calls = [];
    let finishFirst;
    app.window.go.main.App.InstallApk = async (serial, apk) => {
        calls.push([serial, apk]);
        if (calls.length === 1) await new Promise(resolve => { finishFirst = resolve; });
        return {success: true, message: '安装成功（保留数据覆盖安装）'};
    };
    app.run(`globalDevices = ['device-a']; devSelectedApks = ['one.apk','two.apk']; initEventListeners();`);
    const installing = app.run('devInstallApks()');
    await app.run('devInstallApks()');
    app.run(`devRemoveApk(0); globalDevices = ['device-b']; devSyncInstallTargetState();`);
    assert.equal(app.run('devSelectedApks.length'), 2);
    assert.equal(app.element('devInstallBtn').disabled, true);
    assert.equal(app.element('devSelectApksBtn').disabled, true);
    app.events.get('apk-install-progress')({serial:'device-a', apkFile:'one.apk', message:'正在直接流式覆盖安装'});
    assert.match(app.element('devInstallStatus').textContent, /正在直接流式覆盖安装/);
    app.events.get('apk-install-progress')({serial:'other', apkFile:'one.apk', message:'wrong target'});
    assert.doesNotMatch(app.element('devInstallStatus').textContent, /wrong target/);
    const progressLines = [];
    app.element('devOutput').appendChild = line => progressLines.push(line.textContent);
    const transferProgress = '正在直接流式安装：已耗时 2m25s，等待设备安装结果';
    app.events.get('apk-install-progress')({serial:'device-a', apkFile:'one.apk', message:transferProgress});
    assert(app.element('devInstallStatus').textContent.includes(transferProgress));
    assert.equal(progressLines.length, 1);
    assert.doesNotMatch(progressLines[0], /one\.apk/);
    app.run(`devSelectedApks = ['new.apk'];`);
    finishFirst();
    await installing;
    assert.deepEqual(calls, [['device-a','one.apk'],['device-a','two.apk']]);
    assert.equal(app.run('devInstallBusy'), false);
    assert.equal(app.element('devSelectApksBtn').disabled, false);
    assert.equal(app.element('devInstallStatus').textContent, '安装完成：2/2 成功');
});

test('APK install errors restore controls', async () => {
    const app = loadApp();
    app.window.go.main.App.InstallApk = async () => { throw Error('offline'); };
    app.run(`globalDevices = ['device-a']; devSelectedApks = ['one.apk'];`);
    await app.run('devInstallApks()');
    assert.equal(app.run('devInstallBusy'), false);
    assert.equal(app.element('devInstallBtn').disabled, false);
    assert.equal(app.element('devCancelInstallBtn').disabled, true);
    assert.equal(app.element('devCancelInstallBtn').style.display, 'none');
    assert.equal(app.element('devInstallStatus').textContent, '安装完成：0/1 成功');
});

test('APK install updates repeating progress lines in place and supports cancellation', async () => {
    const app = loadApp();
    const calls = [];
    let cancelCalls = 0;
    let resolveFirst;
    app.window.go.main.App.InstallApk = async (serial, apk) => {
        calls.push([serial, apk]);
        return new Promise(resolve => { resolveFirst = resolve; });
    };
    app.window.go.main.App.CancelInstallApk = async () => {
        cancelCalls++;
        resolveFirst({success: false, canceled: true, message: '安装已取消（流式传输阶段中止）'});
        return {success: true, message: '已发送取消请求'};
    };
    app.run(`globalDevices = ['device-a']; devSelectedApks = ['one.apk','two.apk']; initEventListeners();`);
    const lines = [];
    app.element('devOutput').appendChild = line => lines.push(line);
    const installing = app.run('devInstallApks()');
    assert.equal(app.element('devCancelInstallBtn').disabled, false);
    assert.equal(app.element('devCancelInstallBtn').style.display, '');
    const beforeTicks = lines.length;
    app.events.get('apk-install-progress')({serial:'device-a', apkFile:'one.apk', message:'正在直接流式传输：25.0%（20.0 / 80.0 MiB，2.00 MiB/s，已耗时 10s）'});
    app.events.get('apk-install-progress')({serial:'device-a', apkFile:'one.apk', message:'正在直接流式传输：50.0%（40.0 / 80.0 MiB，2.00 MiB/s，已耗时 20s）'});
    app.events.get('apk-install-progress')({serial:'device-a', apkFile:'one.apk', message:'正在直接流式传输：75.0%（60.0 / 80.0 MiB，2.00 MiB/s，已耗时 30s）'});
    assert.equal(lines.length, beforeTicks + 1);
    assert.match(lines[lines.length - 1].textContent, /75\.0%/);
    app.events.get('apk-install-progress')({serial:'device-a', apkFile:'one.apk', message:'正在提交设备安装：已耗时 5s，等待 Package Manager 返回结果'});
    app.events.get('apk-install-progress')({serial:'device-a', apkFile:'one.apk', message:'正在提交设备安装：已耗时 10s，等待 Package Manager 返回结果'});
    assert.equal(lines.length, beforeTicks + 2);
    assert.match(lines[lines.length - 1].textContent, /已耗时 10s/);
    await app.run('devCancelInstall()');
    await installing;
    assert.equal(cancelCalls, 1);
    assert.deepEqual(calls, [['device-a', 'one.apk']]);
    assert.equal(app.run('devInstallBusy'), false);
    assert.equal(app.element('devCancelInstallBtn').style.display, 'none');
    assert.match(app.element('devInstallStatus').textContent, /安装已取消/);
});

test('screenshot locks duplicate clicks and displays its saved path without changing recording status', async () => {
    const app = loadApp();
    const calls = [];
    let complete;
    app.window.go.main.App.CaptureDeviceScreenshot = serial => {
        calls.push(serial);
        return new Promise(resolve => { complete = resolve; });
    };
    app.element('devRecordDevice').value = 'device-a';
    app.element('devRecordStatus').textContent = '录屏已保存';
    const capture = app.run('devTakeScreenshot()');
    await app.run('devTakeScreenshot()');
    assert.deepEqual(calls, ['device-a']);
    assert.equal(app.element('devScreenshotBtn').disabled, true);
    assert.equal(app.element('devRecordDevice').disabled, true);
    app.run('globalDevices = ["device-b"]; devSyncRecordDeviceSelect();');
    assert.equal(app.element('devRecordDevice').value, 'device-a');
    complete({ success: true, clipboardCopied: true, serial: 'device-a', path: 'D:/中文输出/screenshot-1.png', message: '截图已保存并复制：D:/中文输出/screenshot-1.png' });
    await capture;
    assert.equal(app.element('devScreenshotStatus').textContent, '截图已保存并复制：D:/中文输出/screenshot-1.png');
    assert.equal(app.element('devRecordStatus').textContent, '录屏已保存');
    assert.equal(app.element('devScreenshotBtn').disabled, false);
    assert.equal(app.element('devRecordDevice').disabled, false);
    assert.equal(app.run('devScreenshotBusy'), false);
});

test('screenshot remains available during recording and preserves the recording target', async () => {
    const app = loadApp();
    const calls = [];
    app.window.go.main.App.CaptureDeviceScreenshot = async serial => {
        calls.push(serial);
        return { success: true, clipboardCopied: true, path: 'output/screenshot.png', message: '截图已保存并复制：output/screenshot.png' };
    };
    app.run('devRecording = true; devRecordingSerial = "recording-device";');
    app.element('devRecordDevice').value = 'other-device';
    app.element('devRecordStatus').textContent = '录屏中';
    await app.run('devTakeScreenshot()');
    assert.deepEqual(calls, ['recording-device']);
    assert.equal(app.run('devRecording'), true);
    assert.equal(app.element('devRecordToggleBtn').textContent, '停止录屏并保存');
    assert.equal(app.element('devRecordStatus').textContent, '录屏中');
    assert.equal(app.element('devRecordDevice').disabled, true);
    assert.equal(app.element('devScreenshotBtn').disabled, false);
    app.run('devRecordingBusy = true; devRenderRecordingControl();');
    await app.run('devTakeScreenshot()');
    assert.equal(calls.length, 1);
    assert.equal(app.element('devScreenshotBtn').disabled, true);
});

test('screenshot errors restore controls and show the original error safely', async () => {
    for (const throws of [false, true]) {
        const app = loadApp();
        app.window.go.main.App.CaptureDeviceScreenshot = async () => {
            if (throws) throw Error('device offline');
            return { success: false, message: '<device> offline' };
        };
        await app.run('devTakeScreenshot()');
        assert.match(app.element('devScreenshotStatus').textContent, /截图失败：.*offline/);
        assert.equal(app.element('devScreenshotStatus').innerHTML, '');
        assert.equal(app.element('devScreenshotBtn').disabled, false);
        assert.equal(app.run('devScreenshotBusy'), false);
    }
});

test('clipboard failure is distinct from screenshot failure and keeps the saved path', async () => {
    const app = loadApp();
    app.window.go.main.App.CaptureDeviceScreenshot = async () => ({
        success: true, clipboardCopied: false, path: 'output/screenshot.png',
        message: '截图已保存，复制失败：clipboard busy；output/screenshot.png'
    });
    await app.run('devTakeScreenshot()');
    assert.match(app.element('devScreenshotStatus').textContent, /截图已保存，复制失败/);
    assert.match(app.element('devScreenshotStatus').textContent, /output\/screenshot\.png/);
    assert.doesNotMatch(app.element('devScreenshotStatus').textContent, /截图失败/);
    assert.equal(app.element('devScreenshotBtn').disabled, false);
});

test('update download shows cached resume progress, locks check during download, and pauses cleanly', async () => {
    const app = loadApp();
    app.element('updateBadge').removeAttribute = () => {};
    app.element('updateDownloadProgressTrack').removeAttribute = () => {};
    app.element('updateHistoryPanel').hidden = true;
    app.element('updateManifestUrl').value = 'https://example.com/latest.json';

    let resolveDownload;
    let cancelCalls = 0;
    app.window.go.main.App.CheckUpdate = async () => ({
        success: true,
        currentVersion: '2026.1105.1122',
        latestVersion: '2026.1123.1727',
        hasUpdate: true,
        message: '发现新版本 2026.1123.1727',
        url: 'https://example.com/pkg.zip',
        sha256: 'abc123',
        resumableBytes: 50 * 1024 * 1024,
        resumableTotal: 100 * 1024 * 1024
    });
    app.window.go.main.App.DownloadUpdate = () => new Promise(resolve => { resolveDownload = resolve; });
    app.window.go.main.App.CancelUpdateDownload = async () => {
        cancelCalls++;
        resolveDownload({
            success: false,
            canceled: true,
            resumable: true,
            downloaded: 60 * 1024 * 1024,
            total: 100 * 1024 * 1024,
            dir: '/tmp/updates',
            message: '下载已暂停（已保留 60.0 MB / 100.0 MB，下次点击将自动断点续传）'
        });
        return { success: true, message: '正在暂停' };
    };

    await app.run('checkUpdate()');
    assert.equal(app.element('downloadUpdateBtn').textContent, '继续下载更新包');
    assert.match(app.element('updateStatus').textContent, /断点续传/);

    const downloading = app.run('downloadUpdate()');
    assert.equal(app.element('checkUpdateBtn').disabled, true);
    assert.equal(app.element('cancelUpdateDownloadBtn').style.display, '');
    assert.equal(app.element('cancelUpdateDownloadBtn').disabled, false);

    // Clicking checkUpdate while downloading must be ignored.
    let extraCheck = false;
    app.window.go.main.App.CheckUpdate = async () => { extraCheck = true; return { success: true }; };
    await app.run('checkUpdate()');
    assert.equal(extraCheck, false);

    await app.run('cancelUpdateDownload()');
    await downloading;
    assert.equal(cancelCalls, 1);
    assert.equal(app.element('checkUpdateBtn').disabled, false);
    assert.equal(app.element('cancelUpdateDownloadBtn').style.display, 'none');
    assert.equal(app.element('downloadUpdateBtn').textContent, '继续下载更新包');
    assert.equal(app.element('updateDownloadProgressValue').textContent, '已暂停');
    assert.equal(app.element('openUpdateDirBtn').disabled, false);
});

test('ADB helper dialog loads vendors, launches vendor tool, waits and cancels cleanly', async () => {
    const app = loadApp();
    app.run('initEventListeners()');
    const calls = { waits: [], cancels: [], launches: 0, refreshed: 0 };
    let finishWait;
    app.element('devAdbIp').value = '192.168.1.200:5555';
    app.element('adbHelperWaitPort').value = '5555';
    app.element('adbHelperWaitTimeout').value = '60';
    app.window.go.main.App.GetConnectedDevices = async () => { calls.refreshed++; return ['192.168.1.200:5555']; };
    app.window.go.main.App.GetAdbHelperVendors = async () => ([
        { id: 'zte', name: '中兴音箱', tag: '需群内授权码', summary: '中兴指引', steps: ['步骤1'], defaultPort: 5555 },
        { id: 'chaoge', name: '朝歌音箱', tag: '需厂商 PC 工具', summary: '朝歌指引', steps: ['步骤A'], supportsExternalTool: true, defaultPort: 5555 }
    ]);
    app.window.go.main.App.GetAdbVendorToolInfo = async () => ({
        path: 'D:\\Test\\SHCMCC_PC_tools.exe', name: 'SHCMCC_PC_tools.exe', exists: true, supported: true
    });
    app.window.go.main.App.LaunchAdbVendorTool = async () => { calls.launches++; return { success: true, message: '已启动厂商工具：SHCMCC_PC_tools.exe' }; };
    app.window.go.main.App.WaitAndConnectAdb = (requestID, address, timeout) => {
        calls.waits.push({ requestID, address, timeout });
        return new Promise(resolve => { finishWait = resolve; });
    };
    app.window.go.main.App.CancelAdbHelperOperation = async requestID => {
        calls.cancels.push(requestID);
        finishWait({ success: false, canceled: true, address: '192.168.1.200:5555', message: '已停止等待设备开启 ADB' });
        return true;
    };

    await app.run('devAdbHelperOpen()');
    assert.equal(app.element('adbHelperWaitIp').value, '192.168.1.200');
    assert.equal(app.element('adbHelperVendorName').textContent, '中兴音箱');
    assert.equal(app.element('adbHelperToolBox').hidden, true);

    app.run("devAdbHelperSelectVendor('chaoge')");
    assert.equal(app.element('adbHelperVendorName').textContent, '朝歌音箱');
    assert.equal(app.element('adbHelperToolBox').hidden, false);
    assert.equal(app.element('adbHelperLaunchToolBtn').disabled, false);

    await app.run('devAdbHelperLaunchTool()');
    assert.equal(calls.launches, 1);
    assert.match(app.element('adbHelperToolStatus').textContent, /SHCMCC_PC_tools\.exe/);
    // Launch with IP filled automatically starts waiting in one click
    assert.equal(calls.waits.length, 1);
    assert.equal(calls.waits[0].address, '192.168.1.200:5555');
    assert.equal(app.element('adbHelperWaitBtn').textContent, '停止等待');

    // Stale event must be ignored; active event updates progress
    app.events.get('adb-helper-progress')({ requestID: 'stale', progress: { elapsedSec: 50, timeoutSec: 60, message: 'stale' } });
    assert.notEqual(app.element('adbHelperWaitStatus').textContent, 'stale');
    app.events.get('adb-helper-progress')({ requestID: calls.waits[0].requestID, progress: { elapsedSec: 12, timeoutSec: 60, phase: 'waiting-port', message: '已等待 12s' } });
    assert.equal(app.element('adbHelperWaitStatus').textContent, '已等待 12s');
    assert.equal(app.element('adbHelperWaitProgress').value, 12);

    // Closing dialog cancels active wait task
    await app.run('devAdbHelperClose()');
    await Promise.resolve();
    assert.deepEqual(calls.cancels, [calls.waits[0].requestID]);
    assert.equal(app.run('devAdbHelper.mode'), '');
});

test('ADB helper discovers mDNS pair endpoints and clears pairing code after pairing', async () => {
    const app = loadApp();
    let refreshed = 0;
    app.window.go.main.App.GetConnectedDevices = async () => { refreshed++; return ['192.168.1.50:41235']; };
    app.window.go.main.App.DiscoverWirelessPairEndpoints = async () => ([
        { ip: '192.168.1.50', name: 'adb-speaker', pairAddress: '192.168.1.50:37123', connectAddress: '192.168.1.50:41235' }
    ]);
    app.window.go.main.App.PairWirelessAdb = async (reqId, pairAddr, code, connAddr) => ({
        success: true, paired: true, connected: true, pairAddress: pairAddr, connectAddress: connAddr,
        message: '配对并连接成功：' + connAddr
    });

    await app.run('devAdbHelperDiscoverPair()');
    assert.equal(app.element('adbHelperPairAddr').value, '192.168.1.50:37123');
    assert.equal(app.element('adbHelperPairConnectAddr').value, '192.168.1.50:41235');

    app.element('adbHelperPairCode').value = '654321';
    await app.run('devAdbHelperPair()');
    assert.equal(app.element('adbHelperPairCode').value, '');
    assert.equal(app.element('devAdbIp').value, '192.168.1.50:41235');
    assert.equal(refreshed, 1);
});

test('logcat viewer queries with context and exclude options and re-filters locally', async () => {
    const app = loadApp();
    const queryCalls = [];
    const rawLog = [
        '12-09 14:00:00.001 D/SurfaceFlinger(10): frame 1',
        '12-09 14:00:00.002 D/MyApp(100): prepare <request>',
        '12-09 14:00:00.003 I/chatty(10): identical 2 lines',
        '12-09 14:00:00.004 E/MyApp(100): FATAL EXCEPTION <boom>',
        '12-09 14:00:00.005 D/SurfaceFlinger(10): frame 2',
        '12-09 14:00:00.006 E/MyApp(100): at MainActivity.java:42',
        '12-09 14:00:00.007 D/AudioFlinger(20): audio tick 1',
        '12-09 14:00:00.008 D/AudioFlinger(20): audio tick 2',
        '12-09 14:00:00.009 D/MyApp(100): recovered',
        '12-09 14:00:00.010 E/MyApp(100): FATAL EXCEPTION second',
        '12-09 14:00:00.011 D/MyApp(100): trailing line'
    ].join('\n');

    app.window.go.main.App.QueryLogcat = async (serial, opts) => {
        queryCalls.push({ serial, opts: JSON.parse(JSON.stringify(opts)) });
        return {
            success: true,
            message: '日志查询完成',
            command: 'adb -s dev-1 logcat -d -v time -b all -t 300',
            serial: 'dev-1',
            packageName: opts.packageName,
            pid: '100',
            usedPid: true,
            totalLines: 11,
            matchedLines: 2,
            displayedLines: 6,
            excludedLines: 3,
            keyword: opts.keyword,
            excludeKeyword: opts.excludeKeyword,
            contextBefore: opts.contextBefore,
            contextAfter: opts.contextAfter,
            output: 'filtered-by-backend',
            rawOutput: rawLog
        };
    };

    const rendered = { output: [], excludeChips: [], tagChips: [] };
    app.element('devLogOutput').replaceChildren = (...nodes) => { rendered.output = nodes; };
    app.element('devLogExcludeChips').replaceChildren = (...nodes) => { rendered.excludeChips = nodes; };
    app.element('devLogSuggestedTags').replaceChildren = (...nodes) => { rendered.tagChips = nodes; };

    app.element('devLogDevice').value = 'dev-1';
    app.element('devLogBuffer').value = 'all';
    app.element('devLogLines').value = '300';
    app.element('devLogUsePid').checked = true;
    app.element('devLogKeyword').value = 'FATAL EXCEPTION';
    app.element('devLogExcludeKeyword').value = 'SurfaceFlinger, chatty';
    app.element('devLogContextBefore').value = '1';
    app.element('devLogContextAfter').value = '1';

    await app.run('devQueryLogcat()');
    assert.equal(queryCalls.length, 1);
    assert.equal(queryCalls[0].opts.keyword, 'FATAL EXCEPTION');
    assert.equal(queryCalls[0].opts.excludeKeyword, 'SurfaceFlinger, chatty');
    assert.equal(queryCalls[0].opts.contextBefore, 1);
    assert.equal(queryCalls[0].opts.contextAfter, 1);
    assert.equal(app.element('devLogToolbar').hidden, false);
    assert.match(app.element('devLogSummary').textContent, /命中 2 行，展示 6 行（前 1 \/ 后 1）/);
    assert.match(app.element('devLogSummary').textContent, /已排除 3 行/);
    assert.equal(rendered.excludeChips.length, 2);
    assert.equal(rendered.excludeChips[0].textContent, 'SurfaceFlinger ×');
    assert.equal(rendered.excludeChips[1].textContent, 'chatty ×');
    // Suggested high-frequency tags should include AudioFlinger (2) and MyApp (6), not already-excluded SurfaceFlinger.
    assert(rendered.tagChips.some(chip => chip.title && chip.title.includes('AudioFlinger')));
    assert(!rendered.tagChips.some(chip => chip.title && chip.title.includes('SurfaceFlinger')));

    const firstFiltered = JSON.parse(app.run('JSON.stringify(devCurrentFilteredLog)'));
    assert.equal(firstFiltered.matchedLines, 2);
    assert.equal(firstFiltered.displayedLines, 6);
    assert.equal(firstFiltered.excludedLines, 3);
    assert.match(firstFiltered.output, /-- 省略 2 行 --/);
    assert.doesNotMatch(firstFiltered.output, /SurfaceFlinger|chatty/);

    // Clicking a suggested tag adds it to exclude and re-filters instantly without calling QueryLogcat again.
    app.run("devAddLogExcludeTerm('AudioFlinger')");
    assert.equal(queryCalls.length, 1);
    assert.equal(app.element('devLogExcludeKeyword').value, 'SurfaceFlinger, chatty, AudioFlinger');
    const afterExcludeAudio = JSON.parse(app.run('JSON.stringify(devCurrentFilteredLog)'));
    assert.equal(afterExcludeAudio.excludedLines, 5);
    // Once the 2 AudioFlinger lines between groups are excluded, the two context blocks touch (0 omitted).
    assert.doesNotMatch(afterExcludeAudio.output, /-- 省略/);
    assert.equal(afterExcludeAudio.displayedLines, 6);

    // Changing context preset updates immediately without ADB call.
    app.run('devSetLogContext(0, 0)');
    assert.equal(queryCalls.length, 1);
    const exactOnly = JSON.parse(app.run('JSON.stringify(devCurrentFilteredLog)'));
    assert.equal(exactOnly.matchedLines, 2);
    assert.equal(exactOnly.displayedLines, 2);

    // Removing one exclude chip restores only that term's lines.
    app.run("devRemoveLogExcludeTerm('chatty')");
    assert.equal(app.element('devLogExcludeKeyword').value, 'SurfaceFlinger, AudioFlinger');
    assert.equal(app.run('devCurrentFilteredLog.excludedLines'), 4);

    // Ensure unsafe HTML characters in logs are never injected via innerHTML.
    assert.equal(app.element('devLogOutput').innerHTML, '');
});

test('logcat viewer saves locally filtered snapshot, resets filters, and clears cache on clear', async () => {
    const app = loadApp();
    const saveCalls = [];
    app.window.go.main.App.SaveLogcatResult = async payload => {
        saveCalls.push(JSON.parse(JSON.stringify(payload)));
        return { success: true, filePath: 'output/logcat/logcat-filtered.txt', dir: 'output/logcat', message: '当前筛选日志已保存到 output/logcat/logcat-filtered.txt' };
    };
    app.window.go.main.App.ClearDeviceLogcat = async () => ({ success: true, command: 'adb -s dev-1 logcat -b all -c', output: '-', message: '日志已清空' });
    app.context.confirm = () => true;

    app.element('devLogDevice').value = 'dev-1';
    app.element('devLogKeyword').value = 'error';
    app.element('devLogExcludeKeyword').value = 'noise';
    app.element('devLogContextBefore').value = '1';
    app.element('devLogContextAfter').value = '2';

    app.run(`devRenderLogcatResult({
        success: true,
        command: 'adb -s dev-1 logcat -d -v time -b all -t 300',
        serial: 'dev-1',
        packageName: 'com.example.app',
        pid: '555',
        usedPid: true,
        totalLines: 5,
        rawOutput: [
            '12-09 14:00:00.001 D/App(555): noise line',
            '12-09 14:00:00.002 D/App(555): ctx before',
            '12-09 14:00:00.003 E/App(555): error happened',
            '12-09 14:00:00.004 D/App(555): ctx after 1',
            '12-09 14:00:00.005 D/App(555): ctx after 2'
        ].join('\\n')
    });`);

    await app.run('devSaveCurrentLog()');
    assert.equal(saveCalls.length, 1);
    assert.equal(saveCalls[0].keyword, 'error');
    assert.equal(saveCalls[0].excludeKeyword, 'noise');
    assert.equal(saveCalls[0].contextBefore, 1);
    assert.equal(saveCalls[0].contextAfter, 2);
    assert.equal(saveCalls[0].matchedLines, 1);
    assert.equal(saveCalls[0].displayedLines, 4);
    assert.equal(saveCalls[0].excludedLines, 1);
    assert.doesNotMatch(saveCalls[0].output, /noise line/);
    assert.match(app.element('devLogStatus').textContent, /logcat-filtered\.txt/);

    app.run('devResetLogContentFilters()');
    assert.equal(app.element('devLogKeyword').value, '');
    assert.equal(app.element('devLogExcludeKeyword').value, '');
    assert.equal(app.element('devLogContextBefore').value, '0');
    assert.equal(app.element('devLogContextAfter').value, '0');
    assert.equal(app.run('devCurrentFilteredLog.matchedLines'), 5);
    assert.equal(app.run('devCurrentFilteredLog.excludedLines'), 0);

    await app.run('devClearLogcat()');
    assert.equal(app.run('devLastLogcatResult'), null);
    assert.equal(app.element('devLogToolbar').hidden, true);
});

test('logcat viewer handles 100k-line queries via backend cached filtering and full save', async () => {
    const app = loadApp();
    const queryCalls = [];
    const filterCalls = [];
    const saveCachedCalls = [];

    app.window.go.main.App.QueryLogcat = async (serial, opts) => {
        queryCalls.push({ serial, opts: JSON.parse(JSON.stringify(opts)) });
        return {
            success: true,
            message: '日志查询完成，已按 PID 3800 过滤；页面预览最新 5000 / 100000 行',
            command: 'adb -s dev-1 logcat -d -v time -b all -t 100000 --pid 3800',
            serial: 'dev-1',
            packageName: 'com.zjdx.neuralnexus',
            pid: '3800',
            usedPid: true,
            requestedLines: 100000,
            effectiveLines: 100000,
            totalLines: 100000,
            matchedLines: 100000,
            displayedLines: 100000,
            excludedLines: 0,
            previewLines: 5000,
            truncated: true,
            previewStartNo: 95001,
            hasCachedRaw: true,
            topTags: [{ tag: 'OpusConverter', count: 65000 }, { tag: 'ASR', count: 34000 }],
            output: '12-09 14:19:55.000 D/OpusConverter( 3800): encodedBytes has voice\n12-09 14:19:55.100 E/BizCore( 3800): real event'
        };
    };
    app.window.go.main.App.FilterCachedLogcat = async req => {
        filterCalls.push(JSON.parse(JSON.stringify(req)));
        return {
            success: true,
            totalLines: 100000,
            matchedLines: 1000,
            displayedLines: 1000,
            excludedLines: 99000,
            previewLines: 1000,
            truncated: false,
            previewStartNo: 1,
            hasCachedRaw: true,
            topTags: [{ tag: 'BizCore', count: 1000 }],
            output: '12-09 14:19:55.100 E/BizCore( 3800): real event'
        };
    };
    app.window.go.main.App.SaveCachedLogcat = async req => {
        saveCachedCalls.push(JSON.parse(JSON.stringify(req)));
        return {
            success: true,
            filePath: 'output/logcat/logcat-full.txt',
            dir: 'output/logcat',
            message: '当前筛选日志（共 1000 行）已保存到 output/logcat/logcat-full.txt'
        };
    };

    app.element('devLogDevice').value = 'dev-1';
    app.element('devLogPackage').value = 'com.zjdx.neuralnexus';
    app.element('devLogBuffer').value = 'all';
    app.element('devLogUsePid').checked = true;
    app.run('devSetLogLines(100000)');
    assert.equal(app.element('devLogLines').value, '100000');

    await app.run('devQueryLogcat()');
    assert.equal(queryCalls.length, 1);
    assert.equal(queryCalls[0].opts.lines, 100000);
    assert.match(app.element('devLogSummary').textContent, /页面仅预览最新 5000 行（导出\/保存包含全部 100000 行）/);

    // Excluding OpusConverter on a large snapshot delegates to FilterCachedLogcat (not QueryLogcat).
    app.run("devAddLogExcludeTerm('OpusConverter')");
    await new Promise(resolve => setImmediate(resolve));
    assert.equal(queryCalls.length, 1);
    assert.equal(filterCalls.length, 1);
    assert.equal(filterCalls[0].excludeKeyword, 'OpusConverter');
    assert.equal(app.run('devCurrentFilteredLog.excludedLines'), 99000);
    assert.equal(app.run('devCurrentFilteredLog.truncated'), false);

    // Saving uses SaveCachedLogcat for full non-truncated export.
    await app.run('devSaveCurrentLog()');
    assert.equal(saveCachedCalls.length, 1);
    assert.equal(saveCachedCalls[0].excludeKeyword, 'OpusConverter');
    assert.match(app.element('devLogStatus').textContent, /logcat-full\.txt/);
});

test('startup records support deleting a single record and syncing stats and report selection', () => {
    const app = loadApp();
    const alerts = [];
    app.context.alert = message => alerts.push(String(message));
    app.element('perfStatsTotal').checked = true;
    app.element('perfStatsManual').checked = true;
    app.run(`perfRecords = [
        {serial:'dev-1', packageName:'com.example.app', component:'com.example.app/.Main', resultDir:'/run-1', success:true, stopReason:'manual', totalTimeMs:1800, manualDurationMs:2400},
        {serial:'dev-1', packageName:'com.example.app', component:'com.example.app/.Main', resultDir:'/run-2', success:true, stopReason:'manual', totalTimeMs:1900, manualDurationMs:2500},
        {serial:'dev-1', packageName:'com.example.app', component:'com.example.app/.Main', resultDir:'/run-bad', success:true, stopReason:'manual', totalTimeMs:2100, manualDurationMs:9999}
    ].map(perfRecordFromRun);
    perfLastResultDir = '/run-bad';
    document.getElementById('perfOpenResultBtn').disabled = false;
    perfRenderRecords();
    perfCalcStats();`);

    const initialHtml = app.element('perfRecordsBody').innerHTML;
    assert.match(initialHtml, /perfDeleteRecord\(0\)/);
    assert.match(initialHtml, /perfDeleteRecord\(2\)/);
    assert.equal(app.element('perfStatsArea').style.display, 'block');
    assert.match(app.element('perfCompleteSelection').textContent, /已选启动记录 3 条/);

    // Deleting while running or generating a report is blocked.
    app.run('perfTimerRunning = true; perfDeleteRecord(2); perfTimerRunning = false;');
    assert.equal(app.run('perfRecords.length'), 3);
    app.run('perfCompleteBusy = true; perfDeleteRecord(2); perfCompleteBusy = false;');
    assert.equal(app.run('perfRecords.length'), 3);
    assert.equal(alerts.length, 2);
    assert.match(alerts[0], /请先停止后再删除记录/);
    // Out-of-range index is ignored safely.
    app.run('perfDeleteRecord(-1); perfDeleteRecord(99);');
    assert.equal(app.run('perfRecords.length'), 3);

    // Delete the outlier record (#3, index 2): stats hide, fallback resultDir updates, selection count updates.
    app.run('perfDeleteRecord(2);');
    assert.equal(app.run('perfRecords.length'), 2);
    assert.deepEqual(JSON.parse(app.run('JSON.stringify(perfReportResultDirs())')), ['/run-1', '/run-2']);
    assert.equal(app.run('perfLastResultDir'), '/run-2');
    assert.equal(app.element('perfOpenResultBtn').disabled, false);
    assert.equal(app.element('perfStatsArea').style.display, 'none');
    assert.match(app.element('perfCompleteSelection').textContent, /已选启动记录 2 条/);

    // Recalculated average excludes the deleted outlier (mean of 2400 and 2500 = 2450.00).
    app.run('perfCalcStats();');
    assert.match(app.element('perfStatsText').innerHTML, /有效 2 条，平均 <b>2450\.00<\/b> ms/);

    // Delete remaining records: table resets to empty colspan=10 and disables report & result buttons.
    app.run('perfDeleteRecord(0); perfDeleteRecord(0);');
    assert.equal(app.run('perfRecords.length'), 0);
    assert.match(app.element('perfRecordsBody').innerHTML, /colspan="10"/);
    assert.equal(app.element('perfAggregateReportBtn').disabled, true);
    assert.equal(app.element('perfOpenResultBtn').disabled, true);
    assert.equal(app.run('perfLastResultDir'), '');
});

test('ADB command execution streams live output and supports stopping long-running commands', async () => {
    const app = loadApp();
    let finishCommand;
    let cancelCalls = 0;
    app.window.go.main.App.RunAdbCommand = () => new Promise(resolve => { finishCommand = resolve; });
    app.window.go.main.App.CancelAdbCommand = async () => { cancelCalls++; return true; };

    app.run('initEventListeners();');
    app.element('devCommandDevice').value = '192.168.31.80:5555';
    app.element('devCommandInput').value = 'adb shell "ping ark.imruler.com"';

    const pending = app.run('devRunCommand()');
    assert.equal(app.element('devRunCommandBtn').disabled, true);
    assert.equal(app.element('devCancelCommandBtn').disabled, false);
    assert.equal(app.element('devCancelCommandBtn').style.display, 'inline-flex');

    // Live streamed output lines appear before command exits.
    app.events.get('dev-command-output')({ line: '64 bytes from ark.imruler.com: icmp_seq=1 ttl=52 time=18.2 ms', level: 'normal' });

    // Clicking stop invokes CancelAdbCommand and updates button text.
    await app.run('devCancelCommand()');
    assert.equal(cancelCalls, 1);
    assert.equal(app.element('devCancelCommandBtn').disabled, true);
    assert.equal(app.element('devCancelCommandBtn').textContent, '正在停止...');

    finishCommand({ success: false, canceled: true, streamed: true, message: '命令已手动停止', command: 'adb -s 192.168.31.80:5555 shell ping ark.imruler.com', output: '64 bytes' });
    await pending;
    assert.equal(app.element('devRunCommandBtn').disabled, false);
    assert.equal(app.element('devCancelCommandBtn').style.display, 'none');
    assert.equal(app.element('devCommandStatus').textContent, '命令已手动停止');
});

test('batch startup test shows stop button, streams live rounds without duplicates, and cancels cleanly', async () => {
    const app = loadApp();
    let finishBatch;
    let cancelCalls = 0;
    app.window.go.main.App.PerfRunLaunchBatch = () => new Promise(resolve => { finishBatch = resolve; });
    app.window.go.main.App.CancelPerfLaunchBatch = async () => { cancelCalls++; return true; };

    app.run('initEventListeners();');
    app.element('perfDeviceSelect').value = '192.168.31.76:5555';
    app.element('perfComponent').value = 'com.zjdx.neuralnexus/.SplashActivity';
    app.element('perfBatchCount').value = '5';
    app.element('perfBatchInterval').value = '3';
    app.element('perfBatchPostCapture').value = '5';
    app.element('perfBatchForceStop').checked = true;
    app.element('perfBatchClearData').checked = true;
    app.element('perfStatsTotal').checked = true;

    const pending = app.run('perfRunBatch()');
    assert.equal(app.run('perfBatchRunning'), true);
    assert.equal(app.element('perfBatchBtn').disabled, false);
    assert.equal(app.element('perfBatchBtn').textContent, '停止批量测试');

    const round1 = {
        success: true, serial: '192.168.31.76:5555', packageName: 'com.zjdx.neuralnexus',
        component: 'com.zjdx.neuralnexus/.SplashActivity', forceStopBefore: true, clearDataBefore: true,
        stopReason: 'batch', totalTimeMs: 2104, waitTimeMs: 2110, resultDir: '/output/perf/batch-1/run-01'
    };
    app.events.get('perf-batch-progress')({ stage: 'round_start', round: 1, total: 5, message: '第 1/5 轮' });
    assert.match(app.element('perfStatusText').textContent, /第 1\/5 轮/);
    app.events.get('perf-batch-progress')({ stage: 'round_done', round: 1, total: 5, run: round1 });
    assert.equal(app.run('perfRecords.length'), 1);

    // Second click cancels batch test.
    await app.run('perfRunBatch()');
    assert.equal(cancelCalls, 1);
    assert.equal(app.element('perfBatchBtn').disabled, true);
    assert.equal(app.element('perfBatchBtn').textContent, '正在停止...');

    finishBatch({
        success: false, canceled: true, count: 5, successes: 1,
        message: '批量启动测试已停止（已完成 1/5 轮，成功 1 轮）',
        resultDir: '/output/perf/batch-1',
        runs: [round1]
    });
    await pending;
    // Deduplication prevents round1 from being pushed twice.
    assert.equal(app.run('perfRecords.length'), 1);
    assert.equal(app.run('perfBatchRunning'), false);
    assert.equal(app.element('perfBatchBtn').disabled, false);
    assert.equal(app.element('perfBatchBtn').textContent, '批量启动测试');
    assert.match(app.element('perfStatusText').textContent, /已停止/);
});


