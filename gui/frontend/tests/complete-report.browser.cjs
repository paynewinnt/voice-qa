const assert = require('node:assert/strict');
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');
const { pathToFileURL } = require('node:url');
const { test } = require('node:test');
const { chromium } = require('playwright');

test('complete report selects three devices and stays usable on desktop and mobile', {timeout:90000}, async () => {
    const browser = await chromium.launch({headless:true, ...(process.env.PLAYWRIGHT_CHANNEL ? {channel:process.env.PLAYWRIGHT_CHANNEL} : {})});
    const screenshots = process.env.COMPLETE_REPORT_SCREENSHOTS || fs.mkdtempSync(path.join(os.tmpdir(), 'voice-qa-complete-report-'));
    fs.mkdirSync(screenshots, {recursive:true});
    try {
        const page = await browser.newPage();
        const errors = [];
        page.on('pageerror', error => errors.push(error.message));
        await page.route(/^https?:/, route => route.abort());
        await page.addInitScript(() => {
            window.reportRequests = [];
            window.openedReportDirs = [];
            window.go = {main:{App:{
                GetConnectedDevices: async () => ['192.0.2.1:5555','192.0.2.2:5555','192.0.2.3:5555'],
                GetTextList: async () => [], GetConfig: async () => ({template:[]}), GetVoices: async () => [],
                GetPlayDir: async () => 'output', GetSubDirs: async () => [], SetPlayDevice: async () => {},
                GetAppVersion: async () => 'report-test', GetDefaultUpdateURL: async () => '',
                CheckUpdate: async () => ({success:true,hasUpdate:false}),
                GetInstalledPackages: async () => ['com.example.app'],
                GenerateCompletePerformanceReport: async request => {
                    window.reportRequests.push(request);
                    return {success:true,resultDir:'D:/中文输出/performance/reports/complete-1',reportFile:'D:/中文输出/performance/reports/complete-1/性能测试完整报告_20261104.md'};
                },
                OpenDirectory: async dir => { window.openedReportDirs.push(dir); }
            }}};
            window.runtime = {EventsOn(){}};
        });
        await page.goto(pathToFileURL(path.join(__dirname,'../dist/index.html')).href);
        await page.evaluate(() => {
            document.querySelectorAll('.tab-content').forEach(el => el.classList.toggle('active',el.id==='perf'));
            document.querySelectorAll('.tab').forEach(el => el.classList.toggle('active',el.dataset.tab==='perf'));
            perfRecords = Array.from({length:15},(_,i)=>perfRecordFromRun({success:true,serial:'192.0.2.'+(Math.floor(i/5)+1)+':5555',packageName:'com.example.app',component:'com.example.app/.Main',stopReason:'manual',manualDurationMs:2000+i*10,totalTimeMs:800,waitTimeMs:810,forceStopBefore:true,resultDir:'/output/perf/run-'+i}));
            perfRenderRecords();
            for (let i=0;i<3;i++) perfRememberCompleteSource({resultDir:'/output/performance/run-'+i,protocol:{package:'com.example.app',createdAt:'2026-11-04T12:00:00+08:00',devices:['192.0.2.'+(i+1)+':5555']}});
        });
        assert.match(await page.locator('#perfCompleteSelection').textContent(),/15 条.*3 批/);
        assert.equal(await page.locator('#perfCompleteSources input').count(),3);
        await page.locator('#perfCompleteTitle').fill('AI问答性能测试报告');
        for (const [width,height] of [[1920,1009],[1366,768],[390,844],[320,740]]) {
            await page.setViewportSize({width,height});
            await page.locator('.perf-complete-section').scrollIntoViewIfNeeded();
            const layout = await page.locator('.perf-complete-section').evaluate(el => {
                const section = el.getBoundingClientRect();
                return {width:el.clientWidth,scroll:el.scrollWidth,controls:[...el.querySelectorAll('.perf-complete-toolbar input,.perf-complete-toolbar button')].map(control=>{
                    const r=control.getBoundingClientRect();return {left:r.left-section.left,right:r.right-section.left,top:r.top,bottom:r.bottom,width:r.width};
                })};
            });
            assert(layout.scroll<=layout.width,`report panel overflows at ${width}`);
            for (const c of layout.controls) assert(c.left>=0&&c.right<=layout.width+2&&c.width>0,`control clipped at ${width}`);
            await page.locator('.perf-complete-section').screenshot({path:path.join(screenshots,`complete-${width}.png`)});
        }
        await page.locator('#perfCompleteGenerateBtn').click();
        await page.waitForFunction(()=>document.getElementById('perfCompleteStatus').textContent.includes('.md'));
        const first=await page.evaluate(()=>window.reportRequests[0]);
        assert.equal(first.startupResultDirs.length,15);
        assert.equal(first.performanceResultDirs.length,3);
        await page.locator('#perfCompleteSources input').last().uncheck();
        await page.evaluate(()=>perfSelectRecord(0,false));
        await page.locator('#perfCompleteGenerateBtn').click();
        await page.waitForFunction(()=>window.reportRequests.length===2);
        const second=await page.evaluate(()=>window.reportRequests[1]);
        assert.equal(second.startupResultDirs.length,14);
        assert.equal(second.performanceResultDirs.length,2);
        await page.locator('#perfCompleteOpenBtn').click();
        assert.deepEqual(await page.evaluate(()=>window.openedReportDirs),['D:/中文输出/performance/reports/complete-1']);
        assert.deepEqual(errors,[]);
        console.log(`Report screenshots: ${screenshots}`);
    } finally { await browser.close(); }
});
