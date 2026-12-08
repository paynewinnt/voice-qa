const assert = require('node:assert/strict');
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');
const { pathToFileURL } = require('node:url');
const { test } = require('node:test');
const { chromium } = require('playwright');

// Uses only a mock Wails bridge; no real ADB commands or vendor executables are launched.
test('ADB helper wireless modal renders guides, discovers mDNS pair endpoints, prevents XSS, cancels on Escape, and fits small screens', { timeout: 90000 }, async () => {
    const browser = await chromium.launch({
        headless: true,
        ...(process.env.PLAYWRIGHT_CHANNEL ? { channel: process.env.PLAYWRIGHT_CHANNEL } : {})
    });
    const screenshots = process.env.ADB_HELPER_SCREENSHOTS || fs.mkdtempSync(path.join(os.tmpdir(), 'voice-qa-adb-helper-'));
    fs.mkdirSync(screenshots, { recursive: true });
    try {
        const page = await browser.newPage({ viewport: { width: 1366, height: 768 } });
        const errors = [];
        page.on('pageerror', error => errors.push(error.message));
        page.on('console', message => { if (message.type() === 'error') errors.push(message.text()); });
        await page.route(/^https?:/, route => route.abort());
        await page.addInitScript(() => {
            window.helperMock = { events: new Map(), devices: ['192.168.1.200:5555'], cancels: [], launched: 0 };
            const mock = window.helperMock;
            window.runtime = { EventsOn(name, cb) { mock.events.set(name, cb); } };
            window.go = { main: { App: {
                GetConnectedDevices: async () => mock.devices,
                GetTextList: async () => [],
                GetConfig: async () => ({ template: [{ type: 'voice', text: '$MAIN' }] }),
                GetVoices: async () => [{ id: 'piper:zh_CN-huayan-medium', name: 'Piper', engine: 'piper' }],
                GetPlayDir: async () => 'output',
                GetSubDirs: async () => [],
                SetPlayDevice: async () => {},
                GetAppVersion: async () => 'helper-test',
                GetDefaultUpdateURL: async () => '',
                CheckUpdate: async () => ({ success: true, hasUpdate: false }),
                GetAdbHelperVendors: async () => ([
                    { id: 'zte', name: '中兴音箱', tag: '需群内授权码', summary: '中兴指引', steps: ['长按关机键与音量减', '连续点击如下操作6次'], notice: '默认端口 5555', defaultPort: 5555 },
                    { id: 'chaoge', name: '朝歌音箱', tag: '需厂商 PC 工具', summary: '朝歌指引', steps: ['选择并启动 SHCMCC_PC_tools.exe'], supportsExternalTool: true, defaultPort: 5555 }
                ]),
                GetAdbVendorToolInfo: async () => ({
                    path: 'D:\\Test\\<img src=x onerror="window.xssHelper=true">\\SHCMCC_PC_tools.exe',
                    name: 'SHCMCC_PC_tools.exe',
                    exists: true,
                    supported: true
                }),
                LaunchAdbVendorTool: async () => { mock.launched++; return { success: true, message: '已启动厂商工具：SHCMCC_PC_tools.exe' }; },
                DiscoverWirelessPairEndpoints: async () => ([
                    { ip: '192.168.1.50', name: '<img src=x onerror="window.xssHelper=true">', pairAddress: '192.168.1.50:37123', connectAddress: '192.168.1.50:41235' }
                ]),
                WaitAndConnectAdb: async (requestID) => {
                    await new Promise(resolve => { mock.releaseWait = resolve; });
                    return { success: false, canceled: true, address: '192.168.1.200:5555', message: '已停止等待设备开启 ADB' };
                },
                CancelAdbHelperOperation: async requestID => { mock.cancels.push(requestID); mock.releaseWait?.(); return true; }
            } } };
        });

        await page.goto(pathToFileURL(path.join(__dirname, '../dist/index.html')).href);
        await page.waitForFunction(() => document.querySelectorAll('.dev-check').length === 1);
        await page.locator('#devAdbHelperOpenBtn').click();
        await page.waitForFunction(() => devAdbHelper.visible && devAdbHelper.vendors.length === 2);

        // Verify USB tab is removed (wireless-only)
        assert.equal(await page.locator('#adbHelperDialog [role="tab"]').count(), 2);

        // Switch to Pair tab and verify mDNS auto-discovery + XSS safety
        await page.locator('#adbHelperTabPair').click();
        await page.waitForFunction(() => document.getElementById('adbHelperPairAddr').value === '192.168.1.50:37123');
        assert.equal(await page.locator('#adbHelperPairConnectAddr').inputValue(), '192.168.1.50:41235');
        assert.equal(await page.locator('#adbHelperDialog img').count(), 0);
        assert.equal(await page.evaluate(() => !!window.xssHelper), false);

        // Switch back to Vendors, select Chaoge, fill IP and click one-click Launch+Wait
        await page.locator('#adbHelperTabVendors').click();
        await page.locator('.adb-vendor-pill', { hasText: '朝歌音箱' }).click();
        assert(await page.locator('#adbHelperToolBox').isVisible());
        await page.locator('#adbHelperWaitIp').fill('192.168.1.200');
        await page.locator('#adbHelperLaunchToolBtn').click();
        await page.waitForFunction(() => window.helperMock.launched === 1 && devAdbHelper.mode === 'wait');

        // Check responsive bounds across desktop and narrow viewports
        for (const [width, height] of [[1366, 768], [390, 844], [320, 740]]) {
            await page.setViewportSize({ width, height });
            const box = await page.locator('.adb-helper-dialog').evaluate(el => {
                const r = el.getBoundingClientRect();
                return { left: r.left, right: r.right, top: r.top, bottom: r.bottom, pageWidth: document.documentElement.scrollWidth };
            });
            assert(box.left >= 0 && box.right <= width && box.top >= 0 && box.bottom <= height, `adb helper dialog escapes ${width}`);
            assert(box.pageWidth <= width, `page overflow at ${width}: ${box.pageWidth}`);
        }

        // Pressing Escape closes dialog and cancels active wait
        await page.keyboard.press('Escape');
        await page.waitForFunction(() => !devAdbHelper.visible && devAdbHelper.mode === '');
        assert.equal(await page.evaluate(() => window.helperMock.cancels.length), 1);
        assert.deepEqual(errors, []);
        console.log(`ADB helper screenshots: ${screenshots}`);
    } finally {
        await browser.close();
    }
});
