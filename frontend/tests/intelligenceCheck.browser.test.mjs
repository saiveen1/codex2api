import assert from 'node:assert/strict'
import { after, before, test } from 'node:test'
import { fileURLToPath } from 'node:url'
import { mkdir, mkdtemp } from 'node:fs/promises'
import { tmpdir } from 'node:os'
import path from 'node:path'
import { build } from 'vite'
import react from '@vitejs/plugin-react'
import tailwindcss from '@tailwindcss/vite'
import { chromium } from 'playwright'
const root = fileURLToPath(new URL('../', import.meta.url))
let artifactDir
let browser, script, css
const question = { id: 'candy', name: '糖果配对', prompt: '本地演示题目，最终只恢复数字结果。', expected_answer: '21', match_mode: 'exact', max_duration_ms: 20000, enabled: true }
const settings = { adaptive_enabled: false, pause_initial_seconds: 1800, pause_max_seconds: 172800, recovery_initial_seconds: 300, recovery_min_seconds: 120, revision: 1, enabled: false, gpt_model: 'gpt-6-astra', claude_model: 'claude-sonnet-4-6', reasoning_effort: 'high', judge_mode: 'answer', interval_seconds: 300, retry_seconds: 60, timeout_seconds: 180, concurrency: 4, retention: 200, new_accounts_enabled: true, action: 'none', degrade_threshold: 2, recover_threshold: 1, target_group_id: 0, questions: [question] }
const accounts = [{ account_id: 1, account_name: '本地 Codex 测试账号', channel: 'codex', enabled: true, latest_status: 'degraded', failed_streak: 2, passed_streak: 0, action: 'pause', next_due_at: '2026-10-15T13:00:00Z' }]
const run = { id: 11, account_id: 1, account_name: accounts[0].account_name, channel: 'codex', source: 'manual', status: 'degraded', config_revision: 1, model: 'gpt-6-astra', response_model: 'gpt-6-astra', reasoning_effort: 'high', judge_mode: 'answer', question, output: '29', error: '', duration_ms: 4120, input_tokens: 120, output_tokens: 10, reasoning_tokens: 8, created_at: '2026-10-15T12:00:00Z', started_at: '2026-10-15T12:00:00Z', completed_at: '2026-10-15T12:00:04Z', action: 'pause' }
before(async () => {
 artifactDir = process.env.INTELLIGENCE_TEST_ARTIFACT_DIR
  ? path.resolve(process.env.INTELLIGENCE_TEST_ARTIFACT_DIR)
  : await mkdtemp(path.join(tmpdir(), 'codex2api-intelligence-'))
 await mkdir(artifactDir, { recursive: true })
 const result = await build({ configFile: false, root, logLevel: 'silent', plugins: [react(), tailwindcss(), {
  name: 'intelligence-harness', enforce: 'pre',
  resolveId(id) { if (id === 'virtual:intelligence-harness') return '\0intelligence-harness'; if (/^(?:\.\.\/|\.\/)+api$/.test(id)) return '\0mock-api' },
  load(id) {
   if (id === '\0mock-api') return 'export const api = new Proxy({}, { get: (_, name) => (...args) => window.__api(name, args) }); export const getAdminKey = () => "fixture"; export const resetAdminAuthState = () => {}; export const PROXY_POOL_CHANGED = "codex2api:proxy-pool-changed"; export class AdminAPIError extends Error {}'
   if (id !== '\0intelligence-harness') return
   return `import React from 'react'; import {createRoot} from 'react-dom/client'; import {MemoryRouter} from 'react-router-dom';
   import IntelligenceCheck from ${JSON.stringify(path.join(root, 'src/pages/IntelligenceCheck.tsx'))};
   import ClaudeAccounts from ${JSON.stringify(path.join(root, 'src/pages/ClaudeAccounts.tsx'))};
   import Accounts from ${JSON.stringify(path.join(root, 'src/pages/Accounts.tsx'))};
   import {VisibleChannelsProvider} from ${JSON.stringify(path.join(root, 'src/visibleChannels.tsx'))};
   import AccountIntelligenceBar, {AccountIntelligenceActions} from ${JSON.stringify(path.join(root, 'src/components/AccountIntelligenceBar.tsx'))};
   import {useIntelligenceBars} from ${JSON.stringify(path.join(root, 'src/hooks/useIntelligenceBars.ts'))};
   import AccountHealthBar from ${JSON.stringify(path.join(root, 'src/components/AccountHealthBar.tsx'))};
   function BarHarness() { const {bars,error}=useIntelligenceBars('1',0); return React.createElement('div',{style:{maxWidth:'280px'}},React.createElement(AccountIntelligenceActions,{accountID:1,accountName:'fixture@example.test',bar:bars['1']}),React.createElement('div',{id:'reference-health'},React.createElement(AccountHealthBar,{buckets:[{success:9,failed:1}]})),React.createElement(AccountIntelligenceBar,{accountID:1,accountName:'fixture@example.test',bar:bars['1'],error})); }
   import {ToastProvider} from ${JSON.stringify(path.join(root, 'src/components/ToastProvider.tsx'))};
   import ${JSON.stringify(path.join(root, 'src/i18n.ts'))}; import ${JSON.stringify(path.join(root, 'src/index.css'))};
   createRoot(document.getElementById('root')).render(React.createElement(MemoryRouter, {initialEntries:[window.__initialPath||'/']}, React.createElement(ToastProvider,null,
   React.createElement('main',{style:{padding:'24px',maxWidth:'1400px',margin:'0 auto'}}, window.__showBar ? React.createElement(BarHarness) : null, window.__accountsPage ? React.createElement(VisibleChannelsProvider,null,React.createElement(window.__claudePage ? ClaudeAccounts : Accounts)) : React.createElement(IntelligenceCheck)))));`
  },
 }], resolve: { alias: { '@': path.join(root, 'src') } }, define: { 'process.env.NODE_ENV': '"production"' }, build: { write: false, minify: false, rollupOptions: { input: 'virtual:intelligence-harness' }, lib: { entry: 'virtual:intelligence-harness', formats: ['iife'], name: 'IntelligenceHarness' } } })
 const bundle = Array.isArray(result) ? result[0] : result
 script = bundle.output.find(item => item.type === 'chunk').code
 css = bundle.output.filter(item => item.type === 'asset' && item.fileName.endsWith('.css')).map(item => item.source).join('\n')
 browser = await chromium.launch({ headless: true, executablePath: process.env.CHROMIUM_PATH || undefined })
})
after(async () => { await browser?.close() })
async function fixture(t, options = {}) {
 const page = await browser.newPage({ viewport: options.mobile ? { width: 390, height: 844 } : { width: 1280, height: 900 }, colorScheme: options.dark ? 'dark' : 'light' })
 page.setDefaultTimeout(5000); t.after(() => page.close())
 const errors = []; page.on('pageerror', e => errors.push(e.message)); t.after(() => assert.deepEqual(errors, []))
 await page.route('http://intelligence.test/**', route => route.fulfill({ contentType: 'text/html', body: '<!doctype html><html><head><meta name="viewport" content="width=device-width, initial-scale=1"></head><body><div id="root"></div></body></html>' }))
 await page.goto('http://intelligence.test/')
 await page.evaluate(({ settings, accounts, run, options }) => {
  if (options.skipped) run = {...run, status:'skipped', error:'无匹配模型'}
  localStorage.setItem("lang", "zh"); localStorage.setItem("codex2api:accounts:page-mode", "pool"); window.__claudePage = options.claudePage; window.__accountsPage = options.accountsPage; window.__initialPath = options.initialPath; window.__calls = []; window.__config = settings; window.__showBar = options.bar
  window.__bar = { enabled: options.detectionEnabled ?? true, action: 'none', records: ['normal', 'degraded', 'error', 'interrupted'].map((status, i) => ({ id: 10 + i, status, question_name: '糖果配对', duration_ms: 1200, completed_at: run.completed_at })) }
  if (options.dark) document.documentElement.classList.add('dark')
  window.__conflictActive = !!options.conflict
  window.__groupsError = !!options.groupsError
  if (options.conflict) window.__config = {...settings, action: 'switch_group', target_group_id: 1}
  if (options.participantPreview) {
   window.__config = {...settings, enabled:true, rules:[{id:'scope',name:'Team 规则',channel:'codex',group_id:1,automatic:true}]}
   window.__participants = [{account_id:1,account_name:'转组后的原号',groups:[{id:9,name:'降智'}],original_group_ids:[1],recovery:true,state:'due'}]
  }
  const historicalRun = {...run, groups:[{id:1, name:'检测时的旧分组名'}], plan:'plus', rule_id:'premium', rule_name:'Plus 试跑规则', record_only:true, once:!!options.onceHistory};
  window.__api = async (name, args) => {
   window.__calls.push({ name, args })
   const account = { id: 1, name: '本地 Codex 测试账号', email: 'fixture@example.test', account_type: 'oauth', status: 'active', enabled: true, health_tier: 'healthy', created_at: '2026-10-15T12:00:00Z', group_ids: [], models: ['gpt-6-astra'], detail_loaded: true, usage_percent_7d: 12, active_requests: 2, dynamic_concurrency_limit: 200, ...options.accountOverrides }
   if (name === 'getVisibleChannels') return { channels: ['codex', 'claude'] }
   if (name === 'getAccountsPage') return { accounts: [account], total: 1, page: 1, page_size: 20, facets: { tags: [], email_domains: [] }, summary: { total: 1 } }
   if (name === 'getAccount') return account
   if (name === 'getAccountHealthBars') return { buckets: {} }
   if (name === 'getIntelligenceBars') return { bars: { '1': window.__bar } }
   if (name === 'getAccountPageStats') return { stats: {} }
   if (name === 'getAccountLiveState') return { accounts: {} }
   if (name === 'getAPIKeys') return { keys: [] }
   if (name === 'getSettings') return {}
   if (name === 'getProxies') return { proxies: [] }
   if (name === 'getChannelMonitorBillingRates') return { rates: [] }
   if (name === 'getIntelligenceSettings') return window.__config
   if (name === 'listAccountGroups') {
    if (window.__groupsError) throw new Error('本地模拟分组读取失败')
    return { groups: [{ id: 1, name: '隔离分组', channel: 'codex' }, { id: 2, name: 'Claude 隔离', channel: 'claude' }, { id: 3, name: 'Grok 隔离', channel: 'grok' }] }
   }
   if (name === 'getIntelligenceRuleParticipants') {
    if (options.participantError && window.__participantReadError) throw new Error('名单读取出错')
    const rows = window.__participants.filter(row => !!row.paused === !!args[3]).map(row => row.paused ? {...row, state:'paused'} : row)
    const size = options.participantPageSize || 20
    return { items: rows.slice((args[1]-1)*size,args[1]*size), total: rows.length, page: args[1], page_size: size, checked_at: new Date().toISOString() }
   }
   if (name === 'getIntelligenceAccounts') {
    if (options.error) throw new Error('本地模拟读取失败')
    if (options.bulk) {
     const [page, filters] = args, page_size = filters.page_size ?? 20, total = filters.group_id === '1' && filters.plan === 'plus' ? 121 : 201
     const items = Array.from({length: Math.min(page_size, total - (page - 1) * page_size)}, (_, index) => ({ ...accounts[0], account_id: (page - 1) * page_size + index + 1, account_name: `批量测试 #${(page - 1) * page_size + index + 1}`, groups: [{id:1, name:'隔离分组'}], plan:'plus', automatic_effective:false }))
     return { items, total, page, page_size }
    }
    return { items: options.empty ? [] : accounts, total: options.empty ? 0 : 1, page: 1, page_size: 20 }
   }
   if (name === 'getIntelligenceRuns') { if (options.error) throw new Error('本地模拟读取失败'); return { items: options.empty ? [] : (options.pagination ? [{...run,id:args[0] === 2 ? 3 : 21,source:'automatic'},run].sort((a,b)=>b.id-a.id) : [options.trialHistory ? historicalRun : run]), total: options.empty ? 0 : options.pagination ? 22 : 1, page: args[0], page_size: 20 } }
   if (name === 'getIntelligenceRunSummaries') {
    const { question, output, error, ...summary } = historicalRun
    const { prompt, expected_answer, ...questionSummary } = question
    return { items: [{ ...summary, id: args[0] === 2 ? 12 : 11, question: questionSummary }], total: 21, page_size: 20, page: args[0] }
   }
   if (name === 'getIntelligenceRun') return { run: options.trialHistory || options.globalHistory ? { ...historicalRun, id: args[0] } : run }
   if (name === 'saveIntelligenceSettings') {
    if (options.saveError) throw new Error('配置版本冲突')
    if (window.__conflictActive) throw Object.assign(new Error('intelligence check target group is incompatible: 1 enabled accounts belong to another channel'), {details: {code:'intelligence_check_target_conflict',target_group_id:1,target_group_channel:'codex',conflict_count:options.conflictCount || 1,conflicts:[{account_id:68876,account_name:'冲突 Claude 账号',channel:'claude'}]}})
    window.__config = { ...args[0], revision: args[0].revision + 1 }; return window.__config
   }
   if (name === 'createIntelligenceRuns') {
    if (options.createError) throw new Error('检测提交失败')
    if (args[1] === true) return { runs: args[0].slice(1).map(account_id => ({ ...historicalRun, account_id, status:'queued' })), skipped_account_ids:[args[0][0]] }
    window.__bar = {...window.__bar,active_run_id:99,active_status:'queued'}; return { runs: [{...run,id:99,status:'queued'}] }
   }
   if (name === 'setIntelligenceAccounts') { if (options.toggleError || window.__toggleError) throw new Error('保存开关失败'); if (options.togglePending) await new Promise(resolve => { window.__finishToggle = resolve }); if (options.participantPreview) window.__participants.filter(row => args[0].includes(row.account_id)).forEach(row => { row.paused = !args[1] }); if (args[0].includes(68876) && !args[1]) window.__conflictActive=false; window.__bar.enabled=args[1]; return { updated: args[0].length } }
   throw new Error(`unexpected API ${name}`)
  }
 }, { settings, accounts, run, options })
 await page.addStyleTag({ content: css }); await page.addScriptTag({ content: script })
 if (!options.accountsPage) await page.getByRole('heading', { name: '降智检测', exact: true, includeHidden: true }).waitFor({ state: 'attached' })
 return page
}
test('rule participant preview refreshes new accounts and explains moved recovery rows', async t => {
 const page = await fixture(t, {participantPreview:true, mobile:true})
 await page.getByRole('tab', {name:'独立策略'}).click()
 const toggle = page.getByRole('button', {name:'下轮参与账号', exact:true})
 await toggle.waitFor()
 assert.equal(await page.evaluate(() => window.__calls.some(c => c.name === 'getIntelligenceRuleParticipants')), false)
 await toggle.click()
 const preview = page.getByRole('region', {name:'下轮参与账号名单'})
 await preview.getByText('转组后的原号', {exact:true}).waitFor()
 await preview.getByText('恢复复测', {exact:true}).waitFor()
 await preview.getByText('当前分组：降智 · 按原分组匹配：隔离分组', {exact:true}).waitFor()
 await page.evaluate(() => window.__participants.push({account_id:2,account_name:'刚加入的账号',groups:[{id:1,name:'隔离分组'}],recovery:false,state:'scheduled',next_due_at:'2026-11-23T02:00:00Z'}))
 await preview.getByRole('button', {name:'刷新名单'}).click()
 await preview.getByText('刚加入的账号', {exact:true}).waitFor()
 await preview.getByText('尚未到期', {exact:true}).waitFor()
 assert.deepEqual(await page.evaluate(() => window.__calls.filter(c => c.name === 'getIntelligenceRuleParticipants').map(c => c.args.slice(0,2))), [['scope',1],['scope',1]])
 assert.equal(await page.evaluate(() => window.__calls.some(c => c.name === 'createIntelligenceRuns')), false)
 await page.getByRole('switch', {name:'只对命中独立策略的账号自动检测'}).click()
 await preview.getByText(/有未保存改动，以下按已保存规则显示。/).waitFor()
 assert.equal(await page.evaluate(() => window.__config.rules_only), undefined)
 await page.screenshot({path:path.join(artifactDir,'rule-participants-mobile.png'),fullPage:true})
})

test('participant pause and resume use one account, refresh pages and preserve visibility', async t => {
 const page = await fixture(t, {participantPreview:true, participantPageSize:1, togglePending:true})
 await page.evaluate(() => window.__participants.push({account_id:2,account_name:'第二个账号',groups:[],recovery:false,state:'running'}))
 await page.getByRole('tab', {name:'独立策略'}).click()
 await page.getByRole('button', {name:'下轮参与账号', exact:true}).click()
 const preview = page.getByRole('region', {name:'下轮参与账号名单'})
 await preview.getByRole('button', {name:'下一页'}).click()
 await preview.getByText('第二个账号', {exact:true}).waitFor()
 await preview.getByRole('button', {name:'暂停 第二个账号 后续自动检测'}).click()
 await preview.getByText('保存中…', {exact:true}).waitFor()
 assert.equal(await preview.getByRole('button', {name:'已暂停检测'}).isDisabled(), true)
 await page.evaluate(() => { const finish = window.__finishToggle; window.__finishToggle = null; finish() })
 await preview.getByText('转组后的原号', {exact:true}).waitFor()
 await preview.getByRole('button', {name:'已暂停检测'}).click()
 await preview.getByText('第二个账号', {exact:true}).waitFor()
 await preview.getByText('已暂停检测', {exact:true}).waitFor()
 await preview.getByRole('button', {name:'恢复 第二个账号 后续自动检测'}).click()
 await page.waitForFunction(() => window.__calls.filter(c => c.name === 'setIntelligenceAccounts').length === 2 && !!window.__finishToggle)
 await page.evaluate(() => window.__finishToggle())
 await preview.getByText('当前没有已暂停检测的匹配账号。').waitFor()
 await preview.getByRole('button', {name:'下轮参与账号'}).click()
 await preview.getByRole('button', {name:'下一页'}).click()
 await preview.getByText('第二个账号', {exact:true}).waitFor()
 assert.deepEqual(await page.evaluate(() => window.__calls.filter(c => c.name === 'setIntelligenceAccounts').map(c => c.args)), [[[2],false],[[2],true]])
 assert.ok(await page.evaluate(() => window.__calls.some(c => c.name === 'getIntelligenceRuleParticipants' && c.args[3] === true)))
 assert.equal(await page.evaluate(() => window.__calls.some(c => c.name === 'createIntelligenceRuns')), false)
})

test('participant toggle and list errors are visible and retryable', async t => {
 const page = await fixture(t, {participantPreview:true, participantError:true})
 await page.getByRole('tab', {name:'独立策略'}).click()
 await page.getByRole('button', {name:'下轮参与账号', exact:true}).click()
 const preview = page.getByRole('region', {name:'下轮参与账号名单'})
 await preview.getByText('转组后的原号', {exact:true}).waitFor()
 await page.evaluate(() => { window.__toggleError = true })
 await preview.getByRole('button', {name:'暂停 转组后的原号 后续自动检测'}).click()
 await preview.getByText('检测开关保存失败：保存开关失败').waitFor()
 await page.evaluate(() => { window.__toggleError = false; window.__participantReadError = true })
 await preview.getByRole('button', {name:'刷新名单'}).click()
 await preview.getByText('名单读取失败：名单读取出错').waitFor()
 await page.evaluate(() => { window.__participantReadError = false })
 await preview.getByRole('button', {name:'刷新名单'}).click()
 await preview.getByText('转组后的原号', {exact:true}).waitFor()
})

async function openModel(scope, channel = 'GPT / Codex', label = 'GPT / Codex 模型') {
 const disclosure = scope.locator('summary').filter({hasText:new RegExp(`^${channel} 模型设置$`)})
 await disclosure.waitFor()
 if (!await disclosure.evaluate(el => el.parentElement.open)) await disclosure.click()
 const model = scope.getByRole('textbox', {name:label, exact:true})
 await model.waitFor()
 return model
}

test('configuration and questions share one page and preserve their save flow', async t => {
 const page = await fixture(t)
 assert.deepEqual(await page.getByRole('tablist', {name:'降智检测页面'}).getByRole('tab').allTextContents(), ['配置', '独立策略', '检测历史', '批量操作'])
 const config = page.getByRole('region', {name:'检测配置'}), questions = page.getByRole('region', {name:'检测题库'})
 await Promise.all([config.waitFor(), questions.waitFor()])
 const left=await config.boundingBox(),right=await questions.boundingBox()
 assert.ok(left && right && right.x>left.x && Math.abs(right.y-left.y)<1)
 assert.equal(await config.getByRole('spinbutton', {name:/全局检测并发/}).inputValue(), '4')
 await config.getByText('手动和自动检测共享的同时运行上限。自动检测按各账号的到期时间发起，不会凑成一批。', {exact:true}).waitFor()
 assert.equal(await config.getByRole('textbox', {name:'GPT / Codex 模型',exact:true}).count(), 0)
 const model = await openModel(config)
 assert.equal(await model.inputValue(), 'gpt-6-astra')
 assert.match(await model.evaluate(el => document.getElementById(el.getAttribute('aria-describedby')).textContent), /英文逗号、中文逗号或换行/)
 await config.getByText('GPT / Codex 模型', {exact:true}).click()
 assert.equal(await model.evaluate(el => el === el.ownerDocument.activeElement), true)
 await questions.getByRole('button', {name:'编辑',exact:true}).click()
 assert.equal(await page.getByLabel('题目正文').inputValue(),question.prompt)
 await questions.getByText('本地试测答案匹配规则', {exact:true}).click()
 await questions.getByRole('textbox', {name:'模拟模型输出'}).fill('２１')
 await questions.getByText('匹配通过（判定为正常）', {exact:true}).waitFor()
 await model.fill('gpt-6.1-sol')
 await page.getByLabel('题目正文').fill('第一行\n第二行')
 await page.getByRole('button',{name:'保存配置',exact:true}).click()
 await page.getByRole('button',{name:'保存配置',exact:true,disabled:true}).waitFor()
 assert.equal(await page.evaluate(()=>window.__config.gpt_model),'gpt-6.1-sol')
 assert.equal(await page.evaluate(()=>window.__config.questions[0].prompt),'第一行\n第二行')
 assert.equal(await page.evaluate(()=>window.__calls.some(c=>c.name==='getIntelligenceRuns'||c.name==='getIntelligenceRunSummaries')),false)
 await page.screenshot({path:path.join(artifactDir,'settings-light.png'),fullPage:true})
})

test('shared health bar dimensions, three colors, tooltip and record keyboard details',async t=>{
 const page=await fixture(t,{bar:true})
 const bar=page.getByLabel('最近 20 次降智检测，由旧到新')
 await bar.getByRole('button').first().waitFor()
 const dimensions=await page.evaluate(()=>{
  const health=document.querySelector('#reference-health [style]'),check=document.querySelector('[aria-label="最近 20 次降智检测，由旧到新"] [style]')
  return [health.getBoundingClientRect().height,check.getBoundingClientRect().height,health.className,check.className]
 })
 assert.equal(dimensions[0],6);assert.equal(dimensions[1],6);assert.equal(dimensions[2],dimensions[3])
 assert.deepEqual(await bar.locator('[style]').evaluateAll(els=>els.map(el=>el.style.backgroundColor)),['rgb(34, 197, 94)','rgb(239, 68, 68)','rgb(153, 27, 27)'])
 assert.match(await bar.innerText(),/50%/)
 const block=bar.getByRole('button',{name:/糖果配对 · 上游错误/})
 await block.hover();await page.getByRole('tooltip').waitFor()
 assert.match(await page.getByRole('tooltip').innerText(),/1.20 秒/)
 await block.focus();await page.keyboard.press('Enter');await page.getByRole('dialog').waitFor()
 assert.match(await page.getByRole('dialog').innerText(),/29/)
})

test('manual and automatic runs keep spinning until the batch reports completion',async t=>{
 const page=await fixture(t,{bar:true})
 await page.getByRole('button',{name:'立即检测',exact:true}).click()
 const running=page.getByRole('button',{name:'检测中',exact:true})
 await running.waitFor();assert.equal(await running.isDisabled(),true)
 assert.equal(await running.locator('.animate-spin').count(),1)
 await page.evaluate(()=>{window.__bar.active_status='running'})
 await page.waitForTimeout(4300)
 assert.equal(await running.locator('.animate-spin').count(),1)
 assert.equal(await page.evaluate(()=>window.__calls.filter(c=>c.name==='createIntelligenceRuns').length),1)
 assert.deepEqual(await page.evaluate(()=>window.__calls.find(c=>c.name==='createIntelligenceRuns').args), [[1]])
 await page.evaluate(()=>{window.__bar={...window.__bar,active_run_id:undefined,active_status:undefined,records:[...window.__bar.records,{id:99,status:'normal'}]}})
 await page.getByRole('button',{name:'立即检测',exact:true}).waitFor({timeout:6000})
 await page.evaluate(()=>{window.__bar={...window.__bar,active_run_id:100,active_status:'running'}})
 await running.waitFor({timeout:6000});assert.equal(await running.locator('.animate-spin').count(),1)
 await page.evaluate(()=>{window.__bar={...window.__bar,active_run_id:undefined,active_status:undefined,records:[{id:100,status:'normal'}]}})
 await page.getByRole('button',{name:'立即检测',exact:true}).waitFor({timeout:6000})
})

test('dark mobile history cards, pagination, automatic toggle and empty/error states',async t=>{
 const page=await fixture(t,{dark:true,mobile:true,bar:true,pagination:true,detectionEnabled:false})
 const bar=page.getByLabel('最近 20 次降智检测，由旧到新')
 await page.waitForFunction(()=>window.__calls.some(c=>c.name==='getIntelligenceBars'))
 assert.equal(await bar.count(),0)
 assert.equal(await page.locator('#reference-health').isVisible(),true)
 await page.getByRole('button',{name:'检测记录',exact:true}).click()
 const dialog=page.getByRole('dialog');await dialog.locator('article').first().waitFor()
 const toggle=dialog.getByRole('switch',{name:'此账号自动检测'})
 assert.equal(await toggle.isChecked(),false)
 await toggle.click()
 await bar.waitFor({state:'attached'})
 assert.match(await dialog.innerText(),/fixture@example.test/)
 assert.match(await dialog.innerText(),/自动/);assert.match(await dialog.innerText(),/判定原因：答案不匹配/)
 assert.match(await dialog.innerText(),/预期答案：21/);assert.match(await dialog.innerText(),/29/)
 assert.match(await dialog.locator('article').first().innerText(),/#21/)
 await dialog.getByRole('button',{name:'下一页'}).click()
 await page.waitForFunction(()=>window.__calls.some(c=>c.name==='getIntelligenceRuns'&&c.args[0]===2))
 await dialog.getByRole('switch',{name:'此账号自动检测'}).click()
 await page.waitForFunction(()=>window.__calls.some(c=>c.name==='setIntelligenceAccounts'&&c.args[1]===false))
 await bar.waitFor({state:'detached'})
 assert.ok(await page.evaluate(()=>document.documentElement.scrollWidth<=window.innerWidth+1))
 await page.screenshot({path:path.join(artifactDir,'history-dark-mobile.png'),fullPage:true})
 await page.keyboard.press('Escape')
 assert.equal(await page.getByRole('button',{name:'立即检测',exact:true}).isEnabled(),true)
 assert.equal(await page.getByRole('button',{name:'检测记录',exact:true}).isVisible(),true)
 const config=await page.getByRole('region',{name:'检测配置'}).boundingBox(),questions=await page.getByRole('region',{name:'检测题库'}).boundingBox()
 assert.ok(questions.y>config.y)
 await page.screenshot({path:path.join(artifactDir,'settings-dark-mobile.png'),fullPage:true})
 const empty=await fixture(t,{initialPath:'/?account_id=1',empty:true});await empty.getByText(/暂无检测记录，可在/).waitFor()
 const error=await fixture(t,{initialPath:'/?account_id=1',error:true});await error.getByRole('alert').filter({hasText:'本地模拟读取失败'}).waitFor()
})

test('save errors keep drafts and failed requests restore the manual action',async t=>{
 const page=await fixture(t,{saveError:true,bar:true,createError:true})
 await (await openModel(page)).fill('gpt-6-sol')
 await page.getByRole('button',{name:'保存配置',exact:true}).click()
 await page.getByText('配置版本冲突',{exact:true}).waitFor()
 assert.equal(await page.getByLabel('GPT / Codex 模型',{exact:true}).inputValue(),'gpt-6-sol')
 assert.equal(await page.evaluate(()=>window.__config.gpt_model),'gpt-6-astra')
 await page.getByRole('button',{name:'立即检测',exact:true}).click()
 await page.getByText('检测提交失败',{exact:true}).waitFor()
 assert.equal(await page.getByRole('button',{name:'立即检测',exact:true}).isEnabled(),true)
})

test('conflicting accounts can be disabled explicitly and the unsaved configuration retried', async t => {
 const page = await fixture(t, {conflict:true, mobile:true})
 await (await openModel(page)).fill('gpt-6-sol')
 await page.getByRole('button',{name:'保存配置',exact:true}).click()
 const conflict = page.getByRole('alert').filter({hasText:'配置尚未保存'})
 await conflict.waitFor()
 assert.match(await conflict.innerText(),/#68876 · 冲突 Claude 账号 · claude/)
 assert.match(await conflict.innerText(),/隔离分组（codex）/)
 assert.equal(await page.evaluate(()=>window.__calls.filter(c=>c.name==='setIntelligenceAccounts').length),0)
 assert.ok(await page.evaluate(()=>document.documentElement.scrollWidth<=window.innerWidth+1))
 await page.screenshot({path:path.join(artifactDir,'settings-conflict-mobile.png'),fullPage:true})
 await conflict.getByRole('button',{name:'关闭以上 1 个账号的自动检测'}).click()
 await conflict.waitFor({state:'detached'})
 assert.deepEqual(await page.evaluate(()=>window.__calls.find(c=>c.name==='setIntelligenceAccounts').args),[[68876],false])
 assert.equal(await page.getByLabel('GPT / Codex 模型',{exact:true}).inputValue(),'gpt-6-sol')
 assert.equal(await page.evaluate(()=>window.__config.gpt_model),'gpt-6-astra')
 await page.getByRole('button',{name:'保存配置',exact:true}).click()
 await page.getByRole('button',{name:'保存配置',exact:true,disabled:true}).waitFor()
 assert.equal(await page.evaluate(()=>window.__config.gpt_model),'gpt-6-sol')
})

test('failed conflict resolution keeps the account list and configuration draft', async t => {
 const page = await fixture(t, {conflict:true, toggleError:true, conflictCount:201})
 await (await openModel(page)).fill('gpt-6-sol')
 await page.getByRole('button',{name:'保存配置',exact:true}).click()
 const conflict = page.getByRole('alert').filter({hasText:'配置尚未保存'})
 await conflict.waitFor()
 assert.match(await conflict.innerText(),/处理后重新保存可查看剩余冲突/)
 await conflict.getByRole('button',{name:'关闭以上 1 个账号的自动检测'}).click()
 await page.getByText('保存开关失败',{exact:true}).waitFor()
 assert.equal(await conflict.isVisible(),true)
 assert.equal(await page.getByLabel('GPT / Codex 模型',{exact:true}).inputValue(),'gpt-6-sol')
})
async function assertConcurrencyInline(scope) {
 const concurrency = scope.locator('span[title*="当前正在处理 2 个请求"]').first()
 const detect = scope.getByRole('button', {name: '立即检测', exact: true})
 await Promise.all([concurrency.waitFor(), detect.waitFor()])
 const [counter, action] = await Promise.all([concurrency.boundingBox(), detect.boundingBox()])
 assert.ok(counter && action, 'concurrency and action must both be visible')
 assert.ok(Math.abs(counter.y + counter.height/2 - action.y - action.height/2) < 2, 'concurrency stays on the action row')
}
async function assertActionsFollowStatus(scope) {
 const detect = scope.getByRole('button', {name: '立即检测', exact: true})
 const history = scope.getByRole('button', {name: '检测记录', exact: true})
 await detect.waitFor()
 const group = detect.locator('..').locator('..')
 const badge = group.locator('[data-slot="status-badge"]').first()
 const [statusBox, detectBox, historyBox] = await Promise.all([badge.boundingBox(), detect.boundingBox(), history.boundingBox()])
 assert.ok(detectBox.x > statusBox.x + statusBox.width, 'detect follows the status badge')
 assert.ok(historyBox.x > detectBox.x, 'history follows detect')
 assert.ok(Math.abs(detectBox.y + detectBox.height/2 - statusBox.y - statusBox.height/2) < 2, 'actions share the badge row')
 assert.equal(await group.locator('button').count(), 2)
 const actions = scope.getByRole('group', {name: '检测操作'})
 assert.equal(await actions.getByRole('button').count(), 2)
 for (const button of [detect, history]) {
  const appearance = await button.evaluate(el => {
   const style = getComputedStyle(el)
   return { width: el.getBoundingClientRect().width, height: el.getBoundingClientRect().height, iconWidth: el.querySelector('svg').getBoundingClientRect().width, background: style.backgroundColor }
  })
  assert.equal(appearance.background, 'rgba(0, 0, 0, 0)', 'actions have no filled bubble')
  assert.equal(appearance.width,18); assert.equal(appearance.height,18)
  assert.equal(appearance.iconWidth,12)
 }
 assert.equal(await actions.evaluate(el => getComputedStyle(el).backgroundColor), 'rgba(0, 0, 0, 0)', 'the actions do not share a capsule background')

}
test('account table, card and detail show their independent intelligence history', async t => {
 const page = await fixture(t, { accountsPage: true })
 await page.getByRole('button', { name: '表格', exact: true }).click()
 await page.getByLabel('最近 20 次降智检测，由旧到新').waitFor()
 assert.equal(await page.getByRole('button', { name: /糖果配对 · 上游错误/ }).count(), 1)
 await assertActionsFollowStatus(page)
 await assertConcurrencyInline(page)
 await page.locator('[data-account-state-cell="status"]').screenshot({ path: path.join(artifactDir, 'status-compact.png') })
 await page.screenshot({ path: path.join(artifactDir, 'accounts-table.png'), fullPage: true })
 await page.getByRole('button', { name: '卡片', exact: true }).click()
 await page.locator('.codex-account-card').waitFor()
 assert.equal(await page.locator('.codex-account-card').getByLabel('最近 20 次降智检测，由旧到新').count(), 1)
 await assertActionsFollowStatus(page.locator('.codex-account-card'))
 await assertConcurrencyInline(page.locator('.codex-account-card'))
 await page.screenshot({ path: path.join(artifactDir, 'accounts-card.png'), fullPage: true })
 await page.setViewportSize({width:390,height:844})
 await assertActionsFollowStatus(page.locator('.codex-account-card'))
 await assertConcurrencyInline(page.locator('.codex-account-card'))
 assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth + 1))
 await page.screenshot({ path: path.join(artifactDir, 'accounts-card-mobile.png'), fullPage: true })
 await page.setViewportSize({width:1280,height:900})
 await page.locator('.codex-account-card__actions').getByRole('button', { name: '查看详情', exact: true }).click()
 // Detail and quick config share one drawer; "查看详情" opens it on the overview tab.
 const detail = page.getByRole('dialog', { name: 'fixture@example.test', exact: true })
 await detail.getByRole('tab', { name: '概览与状态', exact: true, selected: true }).waitFor()
 const detailBar = detail.getByLabel('最近 20 次降智检测，由旧到新', {exact: true})
 await detailBar.waitFor()
 await detailBar.getByRole('button', { name: /糖果配对 · 上游错误/ }).waitFor()
 await assertActionsFollowStatus(detail)
 await page.screenshot({ path: path.join(artifactDir, 'accounts-detail.png'), fullPage: true })
 assert.ok(await page.evaluate(() => window.__calls.filter(c => c.name === 'getIntelligenceBars').every(c => JSON.stringify(c.args[0])==='[1]')))
 await page.keyboard.press('Escape')
 await detail.waitFor({state: 'hidden'})
})

test('Claude account table and detail receive batch intelligence history', async t => {
 const page = await fixture(t, { accountsPage: true, claudePage: true, accountOverrides: { claude_api: true, claude_auth_kind: 'api_key' } })
 await page.getByLabel('最近 20 次降智检测，由旧到新').waitFor()
 await assertActionsFollowStatus(page)
 await assertConcurrencyInline(page)
 await page.getByRole('row').filter({ hasText: 'fixture@example.test' }).click()
 await page.getByRole('dialog').getByLabel('最近 20 次降智检测，由旧到新').waitFor()
 await assertActionsFollowStatus(page.getByRole('dialog'))
 assert.ok(await page.evaluate(() => window.__calls.filter(c => c.name === 'getIntelligenceBars').every(c => JSON.stringify(c.args[0])==='[1]')))
})


test('adaptive settings can be enabled and saved with an independent long cap', async t => {
 const page = await fixture(t)
 await page.getByRole('switch', {name:'自适应检测',exact:true}).click()
 assert.equal(await page.getByLabel('暂停最大间隔（秒）',{exact:true}).inputValue(),'172800')
 await page.getByLabel('暂停最大间隔（秒）',{exact:true}).fill('259200')
 await page.getByRole('button',{name:'保存配置',exact:true}).click()
 await page.getByRole('button',{name:'保存配置',exact:true,disabled:true}).waitFor()
 assert.equal(await page.evaluate(()=>window.__config.adaptive_enabled),true)
 assert.equal(await page.evaluate(()=>window.__config.pause_max_seconds),259200)
 await page.screenshot({path:path.join(artifactDir,'settings-adaptive.png'),fullPage:true})
})

test('account bar shows recovery progress and persisted next probe', async t => {
 const page = await fixture(t,{bar:true})
 await page.evaluate(()=>{window.__bar={...window.__bar,action:'pause',probe_phase:'recovering',passed_streak:1,next_due_at:'2026-11-03T12:00:00Z'}})
 await page.getByText(/恢复确认 · 连续通过 1 次 · 下次/).waitFor({timeout:6000})
 await page.screenshot({path:path.join(artifactDir,'account-recovering.png'),fullPage:true})
})


test('source switches preserve legacy defaults, change independently and save without altering adaptive policy', async t => {
 const page = await fixture(t)
 const source = label => page.getByRole('switch', {name: label + ' 自动降智检测', exact: true})
 for (const [label, value] of [['GPT / Codex','true'],['Claude','true'],['Grok','false'],['Antigravity','false'],['OpenCode','false']]) {
  assert.equal(await source(label).getAttribute('aria-checked'), value)
 }
 await source('OpenCode').click()
 await source('Claude').click()
 assert.equal(await source('GPT / Codex').getAttribute('aria-checked'), 'true')
 assert.equal(await source('Antigravity').getAttribute('aria-checked'), 'false')
 await source('Grok').click()
 assert.equal(await source('Claude').getAttribute('aria-checked'), 'false')
 const grokModel = await openModel(page, 'Grok', 'Grok 检测模型')
 assert.equal(await grokModel.inputValue(), 'grok-4.5')
 await grokModel.fill('grok-4.7')
 assert.equal(await page.evaluate(()=>window.__calls.filter(c=>c.name==='saveIntelligenceSettings').length),0)
 await page.getByRole('button',{name:'保存配置',exact:true}).click()
 await page.getByRole('button',{name:'保存配置',exact:true,disabled:true}).waitFor()
 const config = await page.evaluate(()=>window.__config)
 assert.deepEqual(config.channels, {codex:true,claude:false,grok:true,antigravity:false,opencode:true})
 assert.equal(config.grok_model,'grok-4.7')
 assert.equal(config.enabled,false)
 assert.equal(config.pause_initial_seconds,1800)
 assert.equal(config.recovery_initial_seconds,300)
 assert.equal(config.adaptive_enabled,false)
})

test('adding a question works on insecure HTTP origins without crypto.randomUUID', async t => {
 const page = await fixture(t)
 // 模拟非安全上下文（HTTP 站点）：randomUUID 不存在，但 getRandomValues 仍在。
 await page.evaluate(() => {
  const source = window.crypto
  const getRandomValues = source.getRandomValues.bind(source)
  Object.defineProperty(window, 'crypto', { value: { getRandomValues } })
 })
 assert.equal(await page.evaluate(() => typeof crypto.randomUUID), 'undefined')
 await page.getByRole('region', { name: '检测题库' }).getByRole('button', { name: '新增题目' }).click()
 await page.getByLabel('题目正文').fill('回退题目正文')
 await page.getByRole('button', { name: '保存配置', exact: true }).click()
 await page.getByRole('button', { name: '保存配置', exact: true, disabled: true }).waitFor()
 const ids = await page.evaluate(() => window.__config.questions.map(q => q.id))
 assert.equal(ids.length, 2)
 assert.notEqual(ids[1], ids[0])
 assert.match(ids[1], /^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/)
 assert.equal(await page.evaluate(() => window.__config.questions[1].prompt), '回退题目正文')
})

async function selectOption(page, label, value, scope = page) {
 await scope.getByRole('button', {name:label, exact:true}).click()
 await page.getByRole('option', {name:value, exact:true}).click()
}

test('global history paginates summary records, forwards filters and loads detail only on demand', async t => {
 const page = await fixture(t, {globalHistory:true})
 await page.getByRole('tab', {name:'检测历史'}).click()
 const panel = page.getByRole('tabpanel', {name:'检测历史'})
 const list = panel.getByRole('list', {name:'检测历史列表'})
 await list.getByText('试跑（只记录）').waitFor()
 assert.equal(await page.evaluate(() => window.__calls.some(c=>c.name==='getIntelligenceRun')), false)
 assert.doesNotMatch(await list.innerText(), /本地演示题目/)
 await panel.getByLabel('账号搜索').fill('本地')
 await selectOption(page,'账号来源','GPT / Codex',panel)
 await selectOption(page,'分组','隔离分组 #1',panel)
 await panel.getByLabel('套餐',{exact:true}).fill(' PLUS ')
 await selectOption(page,'状态','未通过',panel)
 await selectOption(page,'发起方式','手动',panel)
 await selectOption(page,'检测类型','试跑（只记录）',panel)
 await panel.getByLabel('开始时间（含）').fill('2026-10-15T11:00')
 await panel.getByLabel('结束时间（不含）').fill('2026-10-15T13:00')
 await panel.getByRole('button',{name:'下一页'}).click()
 const filter = await page.evaluate(() => window.__calls.findLast(c=>c.name==='getIntelligenceRunSummaries'&&c.args[0]===2).args[1])
 const time = await page.evaluate(() => ['2026-10-15T11:00','2026-10-15T13:00'].map(v=>new Date(v).toISOString()))
 assert.deepEqual(filter, {search:'本地', channel:'codex', group_id:'1', plan:'plus', status:'degraded', source:'manual', from:time[0], before:time[1], record_only:'true'})
 await panel.getByRole('button',{name:'查看详情 #12'}).click()
 const detail = page.getByRole('dialog', {name:'检测详情 #12'})
 await detail.getByText('检测时的旧分组名').waitFor()
 assert.match(await detail.innerText(), /Plus 试跑规则/)
 assert.match(await detail.innerText(), /不执行处置/)
 await detail.getByText(question.prompt).waitFor()
 await page.keyboard.press('Escape')
 await panel.getByRole('button',{name:'查看详情 #12'}).waitFor()
 const account = await fixture(t, {initialPath:'/?account_id=1',trialHistory:true})
 await account.getByRole('dialog').getByText('试跑（只记录）').waitFor()
 const once = await fixture(t, {initialPath:'/?run=11',globalHistory:true,onceHistory:true})
 const onceDetail = once.getByRole('dialog', {name:'检测详情 #11'})
 await onceDetail.getByText('单次降智检测（只记录）', {exact:true}).waitFor()
 assert.match(await onceDetail.innerText(), /不执行处置/)
 await once.keyboard.press('Escape')
 await once.getByRole('tab', {name:'检测历史'}).click()
 await once.getByRole('list', {name:'检测历史列表'}).getByText('单次降智检测（只记录）', {exact:true}).waitFor()
})

test('bulk selection caps filtered IDs, resets on filters, and submits only confirmed trial IDs', async t => {
 const page = await fixture(t, {bulk:true})
 await page.getByRole('tab', {name:'批量操作'}).click()
 const panel = page.getByRole('tabpanel', {name:'批量操作'})
 const all = panel.getByRole('button', {name:'选择全部筛选结果（最多 200 个）'})
 await panel.getByText(/筛选结果超过 200 个/).waitFor()
 assert.equal(await all.isDisabled(),true)
 await panel.getByRole('button',{name:'选择本页'}).click()
 await panel.getByText('已选 20 个账号',{exact:true}).waitFor()
 await panel.getByRole('button',{name:'取消本页选择'}).click()
 await panel.getByText('已选 0 个账号',{exact:true}).waitFor()
 await selectOption(page,'分组','隔离分组 #1',panel)
 await panel.getByLabel('套餐',{exact:true}).fill('plus')
 await all.click()
 await panel.getByText('已选 121 个账号',{exact:true}).waitFor()
 await panel.getByLabel('账号搜索').fill('批量测试')
 await panel.getByText('已选 0 个账号',{exact:true}).waitFor()
 await all.click()
 await panel.getByText('已选 121 个账号',{exact:true}).waitFor()
 await panel.getByRole('button',{name:'立即检测（只记录）',exact:true}).click()
 const confirmation = page.getByRole('dialog')
 assert.match(await confirmation.innerText(), /已选定的 121 个账号/)
 assert.equal(await page.evaluate(() => window.__calls.some(c=>c.name==='createIntelligenceRuns')), false)
 await confirmation.getByRole('button',{name:'确认操作'}).click()
 await panel.getByText(/已创建 120 条检测，跳过 1 个账号/).waitFor()
 const requested = await page.evaluate(() => window.__calls.filter(c=>c.name==='getIntelligenceAccounts'&&c.args[1].page_size).map(c=>[c.args[0],c.args[1].page_size]))
 assert.deepEqual(requested,[[1,100],[2,100],[1,100],[2,100]])
 assert.deepEqual(await page.evaluate(() => window.__calls.find(c=>c.name==='createIntelligenceRuns').args),[Array.from({length:121},(_,i)=>i+1),true])
 await panel.getByRole('button',{name:'选择本页'}).click()
 await panel.getByRole('button',{name:'关闭自动检测',exact:true}).click()
 await page.getByRole('dialog').getByRole('button',{name:'确认操作'}).click()
 await panel.getByText(/已更新 20 个账号/).waitFor()
 assert.deepEqual(await page.evaluate(() => window.__calls.find(c=>c.name==='setIntelligenceAccounts').args),[Array.from({length:20},(_,i)=>i+1),false])
})

test('rules require a matcher and a same-source target, then save priority and overrides', async t => {
 const page = await fixture(t)
 await page.getByRole('tab', {name:'独立策略'}).click()
 await page.getByRole('switch', {name:'只对命中独立策略的账号自动检测'}).click()
 const rules = page.getByRole('region', {name:'分组 / 套餐规则'})
 const add = rules.getByRole('button',{name:'新增规则'})
 await add.click()
 await rules.getByText('请填写分组或套餐码，至少一项。',{exact:true}).waitFor()
 await page.getByRole('button',{name:'保存配置',exact:true}).click()
 assert.equal(await page.evaluate(() => window.__calls.some(c=>c.name==='saveIntelligenceSettings')),false)
 await rules.getByLabel('规则名称').fill('套餐规则')
 await rules.getByLabel('匹配套餐码').fill(' PLUS ')
 await rules.getByRole('switch',{name:'允许自动检测',exact:true}).click()
 await rules.getByRole('switch',{name:'仅检测正常账号',exact:true}).click()
 await selectOption(page,'处置策略','禁用业务调度并转移分组',rules)
 await rules.getByText('转移分组需要选择目标分组。',{exact:true}).waitFor()
 await selectOption(page,'规则目标分组','隔离分组 #1',rules)
 await rules.getByRole('checkbox',{name:question.name}).check()
 await rules.getByLabel('请求超时（秒）').fill('90')
 await add.click()
 await rules.getByLabel('规则名称').fill('组合规则')
 await selectOption(page,'匹配分组','隔离分组 #1',rules)
 await rules.getByLabel('匹配套餐码').fill('pro')
 await rules.getByRole('button',{name:'上移 组合规则'}).click()
 await page.getByRole('button',{name:'保存配置',exact:true}).click()
 await page.getByRole('button',{name:'保存配置',exact:true,disabled:true}).waitFor()
 assert.equal(await page.evaluate(() => window.__config.rules_only), true)
 const saved = JSON.parse(await page.evaluate(() => JSON.stringify(window.__config.rules)))
 assert.deepEqual(saved.map(({id,...rule})=>rule),[
  {name:'组合规则',channel:'codex',automatic:true,group_id:1,plan:'pro'},
  {name:'套餐规则',channel:'codex',automatic:false,normal_only:true,plan:'plus',action:'pause_and_switch_group',target_group_id:1,question_ids:['candy'],timeout_seconds:90},
 ])
 await rules.getByRole('button',{name:'删除 组合规则'}).click()
 await page.getByRole('button',{name:'保存配置',exact:true}).click()
 await page.getByRole('button',{name:'保存配置',exact:true,disabled:true}).waitFor()
 assert.deepEqual(await page.evaluate(()=>window.__config.rules.map(r=>r.name)),['套餐规则'])
})

test('scope can be narrowed next to the master switch before enabling automatic checks', async t => {
 const page = await fixture(t)
 await page.getByRole('tab', {name:'独立策略'}).click()
 await page.getByText('自动检测总开关已关闭，独立策略不会自动执行。').waitFor()
 await page.getByRole('button', {name:'查看总开关'}).click()
 await selectOption(page, '自动检测范围', '仅命中独立策略')
 await page.getByRole('switch', {name:'自动检测总开关',exact:true}).click()
 await page.getByRole('button', {name:'保存配置',exact:true}).click()
 await page.getByRole('button', {name:'保存配置',exact:true,disabled:true}).waitFor()
 assert.deepEqual(await page.evaluate(() => [window.__config.rules_only, window.__config.enabled]), [true, true])
})

test('group retry preserves a draft and the combined global action saves both settings', async t => {
 const page = await fixture(t, {groupsError:true})
 const config = page.getByRole('region', {name:'检测配置'})
 const groupError = page.getByRole('alert').filter({hasText:'本地模拟分组读取失败'})
 await groupError.waitFor()
 const policy = config.getByRole('group', {name:'达到未通过阈值时'})
 const action = '禁用业务调度并转移分组'
 assert.equal(await config.getByRole('button', {name:'目标分组', exact:true}).count(), 0)
 await policy.getByText(action, {exact:true}).click()
 assert.equal(await policy.getByRole('radio', {name:action, exact:true}).isChecked(), true)
 await page.evaluate(() => { window.__groupsError = false })
 await groupError.getByRole('button', {name:'重试'}).click()
 await groupError.waitFor({state:'hidden'})
 assert.equal(await policy.getByRole('radio', {name:action, exact:true}).isChecked(), true)
 await selectOption(page, '目标分组', '隔离分组（Codex）', config)
 await config.getByText('禁用业务调度并切入「隔离分组」', {exact:true}).waitFor()
 await config.getByText('连续 1 次正常后恢复调度并还原原分组', {exact:true}).waitFor()
 await page.getByRole('button', {name:'保存配置', exact:true}).click()
 await page.getByRole('button', {name:'保存配置', exact:true, disabled:true}).waitFor()
 assert.deepEqual(await page.evaluate(() => [window.__config.action, window.__config.target_group_id]), ['pause_and_switch_group', 1])
 assert.equal(await page.evaluate(() => window.__calls.filter(c => c.name === 'getIntelligenceSettings').length), 1)
})

test('history tab cannot save drafts; returning to configuration can discard them', async t => {
 const page = await fixture(t)
 await (await openModel(page)).fill('draft-model')
 await page.getByRole('status').getByText('已变更：模型与判定', {exact:true}).waitFor()
 await page.getByRole('tab', {name:'检测历史'}).click()
 assert.equal(await page.getByRole('button', {name:'保存配置',exact:true}).count(), 0)
 assert.equal(await page.getByRole('button', {name:'立即保存',exact:true}).count(), 0)
 assert.equal(await page.evaluate(() => window.__calls.some(c => c.name === 'saveIntelligenceSettings')), false)
 await page.getByRole('tab', {name:'配置',exact:true}).click()
 const model = await openModel(page)
 assert.equal(await model.inputValue(), 'draft-model')
 await page.getByRole('button', {name:'放弃更改',exact:true}).click()
 assert.equal(await model.inputValue(), 'gpt-6-astra')
 assert.equal(await page.getByRole('button', {name:'保存配置',exact:true}).isDisabled(), true)
})

test('ordered models save as strings and skipped history remains neutral and filterable', async t => {
 const page = await fixture(t, {skipped:true, initialPath:'/?account_id=1'})
 const dialog = page.getByRole('dialog')
 await dialog.getByText('已跳过（无匹配模型）').waitFor()
 await dialog.getByText('判定原因：无匹配模型，未参与判定').waitFor()
 await dialog.getByText('跳过原因', {exact:true}).waitFor()
 await page.keyboard.press('Escape')
 await dialog.waitFor({state:'hidden'})
 const globalModel = await openModel(page)
 await globalModel.fill('first，second\nthird')
 await page.getByRole('tab', {name:'独立策略'}).click()
 const rules = page.getByRole('region', {name:'分组 / 套餐规则'})
 await rules.getByRole('button', {name:'新增规则'}).click()
 await rules.getByLabel('匹配套餐码').fill('plus')
 const ruleModel = rules.getByLabel('检测模型', {exact:true})
 await ruleModel.fill('rule-a\nrule-b')
 await page.getByRole('button', {name:'保存配置',exact:true}).click()
 await page.getByText('检测配置、规则和题库已保存', {exact:true}).waitFor()
 await page.getByRole('button', {name:'保存配置',exact:true,disabled:true}).waitFor()
 assert.deepEqual(await page.evaluate(() => [window.__config.gpt_model, window.__config.rules[0].model]), ['first,second,third','rule-a,rule-b'])
 assert.equal(await ruleModel.inputValue(), 'rule-a,rule-b')
 await page.getByRole('tab', {name:'配置',exact:true}).click()
 assert.equal(await (await openModel(page)).inputValue(), 'first,second,third')
 await page.getByRole('tab', {name:'检测历史'}).click()
 const panel = page.getByRole('tabpanel', {name:'检测历史'})
 await selectOption(page, '状态', '已跳过（无匹配模型）', panel)
 await page.waitForFunction(() => window.__calls.some(c => c.name === 'getIntelligenceRunSummaries' && c.args[1].status === 'skipped'))
 await panel.getByRole('list', {name:'检测历史列表'}).getByText('已跳过（无匹配模型）', {exact:true}).waitFor()
})
