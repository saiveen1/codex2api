import assert from 'node:assert/strict'
import { after, before, test } from 'node:test'
import { fileURLToPath } from 'node:url'
import path from 'node:path'
import { build } from 'vite'
import react from '@vitejs/plugin-react'
import tailwindcss from '@tailwindcss/vite'
import { chromium } from 'playwright'

const root = fileURLToPath(new URL('../', import.meta.url))
let browser, script, css
before(async () => {
  const entry = 'virtual:diagnostic-archive-fixture'
  const result = await build({
    configFile: false, root, logLevel: 'silent',
    plugins: [react(), tailwindcss(), {
      name: 'diagnostic-archive-fixture',
      resolveId(id) { if (id === entry) return `\0${entry}` },
      load(id) {
        if (id !== `\0${entry}`) return
        return `import React, {useState} from 'react'; import {createRoot} from 'react-dom/client';
          import {MemoryRouter} from 'react-router-dom';
          import {DiagnosticDetailsButton, diagnosticContextSummary} from ${JSON.stringify(path.join(root, 'src/components/DiagnosticDetailsDialog.tsx'))};
          import ${JSON.stringify(path.join(root, 'src/i18n.ts'))};
          import ${JSON.stringify(path.join(root, 'src/index.css'))};
          const h = React.createElement;
          function Fixture() {
            const [log, setLog] = useState(window.__initialLog);
            window.__setFixtureLog = setLog;
            return h('main', null,
              h('p', {id:'row-summary'}, diagnosticContextSummary(log.diagnostic_context, log.error_message)),
              h(DiagnosticDetailsButton, {log, onSearchRequest: id => { window.__searched = id }}));
          }
          createRoot(document.getElementById('root')).render(h(MemoryRouter, null, h(Fixture)));`
      },
    }],
    resolve: { alias: { '@': path.join(root, 'src') } },
    define: { 'process.env.NODE_ENV': '"production"' },
    build: { write: false, minify: false, rollupOptions: { input: entry }, lib: { entry, formats: ['iife'], name: 'DiagnosticArchiveFixture' } },
  })
  const bundle = Array.isArray(result) ? result[0] : result
  script = bundle.output.find(item => item.type === 'chunk').code
  css = bundle.output.filter(item => item.type === 'asset' && item.fileName.endsWith('.css')).map(item => item.source).join('\n')
  browser = await chromium.launch({ headless: true, executablePath: process.env.CHROMIUM_PATH || undefined, args: ['--no-sandbox'] })
})
after(async () => { await browser?.close() })

const errorDigest = 'a0123456789bcdef'.repeat(4)
const submittedDigest = 'b1234567890acdef'.repeat(4)
const inputUrl = '/api/admin/prompt-filter/requests/41/diagnostic-input'
const errorUrl = `${inputUrl}?part=error_raw&digest=${errorDigest}`
const submittedUrl = `${inputUrl}?part=submitted&digest=${submittedDigest}`
const full = (text, encoding = 'utf-8') => ({ text, encoding, truncated: false })
const event = {
  schema: 2, event: 'attempt_outcome', stage: 'upstream_stream', outcome: 'failure', outcome_status: 400,
  downstream_http_status: 200, request_id: 'fixture-linked-request', retry_scheduled: true,
  request: { inspection: 'complete', reasoning_effort: 'minimal', tool_types: { web_search: 1 } },
  attempt: { protocol: 'http', request_capture: 'decoded_transport', request_encoding: 'zstd', request: { inspection: 'complete', reasoning_effort: 'high', tool_types: { function: 2 } } },
  error: { source: 'upstream_stream', detail: 'structured', message_class: 'web_search_requires_higher_reasoning_effort' },
  prompt_archive: { status: 'recorded', record_id: 41, error_digest: errorDigest, submitted_digest: submittedDigest },
}
const log = (diagnostic, status_code = 200) => ({ id: 1, status_code, request_id: 'fixture-linked-request', endpoint: '/v1/responses', diagnostic_context: diagnostic === undefined ? undefined : JSON.stringify(diagnostic) })

async function fixture(t, initialLog) {
  const page = await browser.newPage({ viewport: { width: 390, height: 844 }, reducedMotion: 'reduce' })
  page.setDefaultTimeout(5000)
  const errors = []
  const images = []
  page.on('pageerror', error => errors.push(error.message))
  page.on('request', request => { if (request.url().includes('archive-img.test')) images.push(request.url()) })
  t.after(async () => { await page.close(); assert.deepEqual(errors, []); assert.deepEqual(images, []) })
  await page.route('http://diagnostic-archive.test/', route => route.fulfill({
    contentType: 'text/html', body: '<!doctype html><html><meta name="viewport" content="width=device-width, initial-scale=1"><div id="root"></div></html>',
  }))
  await page.goto('http://diagnostic-archive.test/')
  await page.evaluate(initialLog => {
    localStorage.setItem('admin_key', 'fixture-admin-key')
    window.__initialLog = initialLog
    window.__calls = []
    Object.defineProperty(navigator, 'clipboard', { configurable: true, value: { writeText: async text => { window.__copied = text } } })
    // Intentionally honor neither cancellation nor response ordering in the mock.
    window.fetch = (url, options) => new Promise(resolve => {
      window.__calls.push({
        url, key: new Headers(options.headers).get('X-Admin-Key'), method: options.method, cache: options.cache, signal: options.signal,
        respond: (status, body) => resolve(new Response(JSON.stringify(body), { status })),
      })
    })
  }, initialLog)
  await page.addStyleTag({ content: css })
  await page.addScriptTag({ content: script })
  const button = page.getByRole('button', { name: '诊断详情', exact: true })
  await button.waitFor()
  return {
    page, button,
    dialog: page.getByRole('dialog'),
    setLog: (next) => page.evaluate(value => window.__setFixtureLog(value), next),
    respond: async (index, status, body) => {
      await page.waitForFunction(index => window.__calls.length > index, index)
      await page.evaluate(({ index, status, body }) => window.__calls[index].respond(status, body), { index, status, body })
    },
  }
}

const archiveRegion = dialog => dialog.getByRole('region', { name: '客户端原始请求正文', exact: true })
const failureRegion = dialog => dialog.getByRole('region', { name: '已记录的错误' })

test('failed detail shows and copies complete originals separately from safe JSON', async t => {
  const { page, dialog, button, respond } = await fixture(t, log(event))
  const prompt = '\r\n  exact archive prompt  \n![literal](https://archive-img.test/markdown)\n<img src="https://archive-img.test/html">\n' + 'long body\n'.repeat(8000) + 'end of body  '
  const rawError = '  private upstream error fixture\r\n<img src="https://archive-img.test/error">  '
  const submitted = 'KLUv/Q==' // Original Zstandard magic bytes in Base64.
  assert.equal(await page.evaluate(() => window.__calls.length), 0)
  await button.focus()
  await page.keyboard.press('Enter')
  const archive = archiveRegion(dialog)
  await archive.getByText(/正在读取/).waitFor()
  await page.waitForFunction(() => window.__calls.length === 2)
  const calls = await page.evaluate(() => window.__calls.map(({ url, key, method, cache }) => ({ url, key, method, cache })))
  assert.deepEqual(calls.map(call => call.url).sort(), [inputUrl, errorUrl].sort())
  for (const { key, method, cache } of calls) assert.deepEqual({ key, method, cache }, { key: 'fixture-admin-key', method: 'GET', cache: 'no-store' })
  await respond(calls.findIndex(call => call.url === inputUrl), 200, full(prompt))
  await respond(calls.findIndex(call => call.url === errorUrl), 200, full(rawError))
  assert.equal(await archive.getByRole('region', { name: '客户端原始请求正文内容' }).textContent(), prompt)
  const error = failureRegion(dialog)
  assert.equal(await error.getByRole('region', { name: '上游错误原文内容' }).textContent(), rawError)
  await archive.getByRole('button', { name: '复制客户端原始请求正文' }).click()
  assert.equal(await page.evaluate(() => window.__copied), prompt)
  await error.getByRole('button', { name: '复制上游错误原文' }).click()
  assert.equal(await page.evaluate(() => window.__copied), rawError)
  assert.match(await error.innerText(), /web_search.*minimal/)
  assert.match(await error.innerText(), /来源：上游流/)
  assert.equal(await dialog.locator('img').count(), 0)
  assert.equal(await archive.evaluate(node => node.previousElementSibling?.getAttribute('data-slot')), 'dialog-header')
  const comparison = dialog.getByRole('region', { name: '推理与工具对照' })
  assert.match(await comparison.innerText(), /客户端入站\s+推理强度：minimal\s+工具类型：web_search: 1/)
  assert.match(await comparison.innerText(), /该次尝试的上游实发\s+推理强度：high\s+工具类型：function: 2/)
  assert.equal(await page.evaluate(() => window.__calls.length), 2)
  await comparison.getByText('上游实发原文', { exact: true }).click()
  await respond(2, 200, full(submitted, 'base64'))
  assert.equal(await page.evaluate(() => window.__calls[2].url), submittedUrl)
  await comparison.getByText('原始字节以可还原的 Base64 显示和复制。').waitFor()
  await comparison.getByText('请求传输编码：zstd').waitFor()
  assert.equal(await comparison.getByRole('region', { name: '上游实发原文内容' }).textContent(), submitted)
  await comparison.getByRole('button', { name: '复制上游实发原文 (Base64)' }).click()
  assert.equal(await page.evaluate(() => window.__copied), submitted)
  const downloadEvent = page.waitForEvent('download')
  await dialog.getByRole('button', { name: '导出本次诊断（含原文）' }).click()
  await page.waitForFunction(() => window.__calls.length === 6)
  for (const [index, body] of [[3, full(prompt)], [4, full(submitted, 'base64')], [5, full(rawError)]]) await respond(index, 200, body)
  const stream = await (await downloadEvent).createReadStream()
  const chunks = []; for await (const chunk of stream) chunks.push(chunk)
  const exported = JSON.parse(Buffer.concat(chunks).toString())
  assert.deepEqual([exported.ingress, exported.submitted, exported.error_raw], [full(prompt), full(submitted, 'base64'), full(rawError)])
  assert.equal(exported.event.request_id, event.request_id)
  await dialog.getByText('有记录安排重试，具体命中规则未记录。').waitFor()
  assert.equal(await dialog.evaluate(node => node.scrollWidth <= node.clientWidth), true)
  await dialog.getByText(/安全 JSON \/ safe JSON disclosure/).click()
  assert.deepEqual(JSON.parse(await dialog.locator('pre').textContent()), event)
  await dialog.getByRole('button', { name: '复制安全 JSON' }).click()
  assert.equal(await page.evaluate(() => window.__copied), JSON.stringify(event))
  assert.doesNotMatch(await page.locator('#row-summary').textContent(), /exact archive prompt|private upstream error fixture/)
  await dialog.getByRole('button', { name: '查看同一请求的记录' }).click()
  await dialog.waitFor({ state: 'hidden' })
  assert.equal(await page.evaluate(() => window.__searched), 'fixture-linked-request')
  assert.doesNotMatch(await page.locator('body').textContent(), /exact archive prompt|private upstream error fixture/)
})

test('archive unavailable, legacy, invalid ID and HTTP failures are distinct and never guessed', async t => {
  const { page, dialog, button, setLog, respond } = await fixture(t, log({ schema: 2, outcome: 'success', prompt_archive: event.prompt_archive }))
  await button.click()
  await dialog.waitFor()
  assert.equal(await archiveRegion(dialog).count(), 0)
  const archive = archiveRegion(dialog)
  await setLog(log(undefined, 400))
  await archive.getByText(/历史记录未提供归档状态/).waitFor()
  await setLog(log({ ...event, prompt_archive: { status: 'recorded', record_id: '41' } }))
  await archive.getByText(/没有有效的归档记录 ID/).waitFor()
  await setLog(log({ ...event, prompt_archive: { status: 'key_excluded', record_id: 41 } }))
  await archive.getByText(/此 Key 已排除归档/).waitFor()
  await setLog(log({ ...event, prompt_archive: { status: 'unavailable' } }))
  await archive.getByText(/无法判断是否归档/).waitFor()
  assert.equal(await page.evaluate(() => window.__calls.length), 0)

  await setLog(log({ ...event, prompt_archive: { status: 'recorded', record_id: 41, error_digest: errorDigest.toUpperCase() } }))
  await respond(0, 200, { ...full('partial text must not appear'), truncated: true })
  await archive.getByText(/未返回完整的客户端原始请求正文/).waitFor()
  assert.doesNotMatch(await archive.innerText(), /partial text must not appear/)
  assert.deepEqual(await page.evaluate(() => window.__calls.map(call => call.url)), [inputUrl])
  await failureRegion(dialog).getByText(/没有此失败记录可读取的上游错误原文/).waitFor()
  await dialog.getByText(/没有该次尝试可读取的上游实发原文/).waitFor()

  for (const [index, status, record_id, label] of [[1, 404, 42, /归档中未找到.*404/], [2, 403, 43, /没有读取此归档的权限/], [3, 401, 44, /需要管理员身份验证/]]) {
    await setLog(log({ ...event, prompt_archive: { status: 'recorded', record_id } }))
    await respond(index, status, { error: 'unsafe error payload' })
    await archive.getByText(label).waitFor()
    assert.doesNotMatch(await archive.innerText(), /unsafe error payload/)
    assert.equal(await page.evaluate(index => window.__calls[index].url, index), `/api/admin/prompt-filter/requests/${record_id}/diagnostic-input`)
  }
})

test('failure-only UUID loads, copies and exports complete originals through the admin route', async t => {
  const captureId = '12345678-1234-4abc-8def-123456789abc'
  const base = `/api/admin/prompt-filter/requests/${encodeURIComponent(captureId)}/diagnostic-input`
  const receipt = { status: 'failure_only', capture_id: captureId, submitted_digest: submittedDigest, error_digest: errorDigest }
  const { page, dialog, button, respond } = await fixture(t, log({ ...event, prompt_archive: receipt }))
  const ingress = full('\r\n原始 input\r\n\u0000 tail')
  const submitted = full('AP+A/w==', 'base64')
  const error = full('上游错误\r\n  exact')
  await button.click()
  await page.waitForFunction(() => window.__calls.length === 2)
  const calls = await page.evaluate(() => window.__calls.map(({ url, key }) => ({ url, key })))
  assert.deepEqual(calls.map(call => call.url).sort(), [base, `${base}?part=error_raw&digest=${errorDigest}`].sort())
  assert.ok(calls.every(call => call.key === 'fixture-admin-key'))
  await respond(calls.findIndex(call => call.url === base), 200, ingress)
  await respond(calls.findIndex(call => call.url.includes('part=error_raw')), 200, error)
  const archive = archiveRegion(dialog)
  assert.equal(await archive.getByRole('region', { name: '客户端原始请求正文内容' }).textContent(), ingress.text)
  await archive.getByRole('button', { name: '复制客户端原始请求正文' }).click()
  assert.equal(await page.evaluate(() => window.__copied), ingress.text)
  await failureRegion(dialog).getByRole('button', { name: '复制上游错误原文' }).click()
  assert.equal(await page.evaluate(() => window.__copied), error.text)
  await dialog.getByText('上游实发原文', { exact: true }).click()
  await respond(2, 200, submitted)
  assert.equal(await page.evaluate(() => window.__calls[2].url), `${base}?part=submitted&digest=${submittedDigest}`)
  await dialog.getByRole('button', { name: '复制上游实发原文 (Base64)' }).click()
  assert.equal(await page.evaluate(() => window.__copied), submitted.text)
  const download = page.waitForEvent('download')
  await dialog.getByRole('button', { name: '导出本次诊断（含原文）' }).click()
  await page.waitForFunction(() => window.__calls.length === 6)
  for (const [index, body] of [[3, ingress], [4, submitted], [5, error]]) await respond(index, 200, body)
  const stream = await (await download).createReadStream()
  const chunks = []; for await (const chunk of stream) chunks.push(chunk)
  const exported = JSON.parse(Buffer.concat(chunks).toString())
  assert.equal(exported.archive_id, captureId)
  assert.deepEqual([exported.ingress, exported.submitted, exported.error_raw], [ingress, submitted, error])
  assert.deepEqual(Buffer.from(exported.submitted.text, 'base64'), Buffer.from([0, 255, 128, 255]))
})

test('recovered or pending failure-only archive 404 and disabled diagnostics do not guess or search by time', async t => {
  const captureId = '12345678-1234-4abc-8def-123456789abc'
  const receipt = { status: 'failure_only', capture_id: captureId }
  const { page, dialog, button, respond, setLog } = await fixture(t, log({ ...event, prompt_archive: receipt }))
  await button.click()
  await respond(0, 404, { error: 'not found' })
  const archive = archiveRegion(dialog)
  await archive.getByText(/没有可用的失败请求归档.*404/).waitFor()
  assert.match(await archive.innerText(), /仍在处理.*最终成功后已丢弃.*过期.*排除.*不可用.*无法确定/)
  await dialog.getByRole('button', { name: '导出本次诊断（含原文）' }).click()
  await respond(1, 404, { error: 'not found' })
  await dialog.getByRole('alert').filter({ hasText: '未导出文件' }).waitFor()
  await setLog(log({ ...event, prompt_archive: { status: 'diagnostics_off' } }))
  await archive.getByText(/独立的失败请求诊断开关未开启.*不表示提示词检查已关闭/).waitFor()
  assert.deepEqual(await page.evaluate(() => window.__calls.map(call => call.url)), [
    `/api/admin/prompt-filter/requests/${captureId}/diagnostic-input`,
    `/api/admin/prompt-filter/requests/${captureId}/diagnostic-input`,
  ])
})

test('changing a digest or closing the dialog aborts and discards stale archive responses', async t => {
  const { page, dialog, button, setLog, respond } = await fixture(t, log(event))
  const nextDigest = 'c'.repeat(64)
  await button.click()
  await page.waitForFunction(() => window.__calls.length === 2)
  const oldError = await page.evaluate(url => window.__calls.findIndex(call => call.url === url), errorUrl)
  const oldInput = await page.evaluate(url => window.__calls.findIndex(call => call.url === url), inputUrl)
  await setLog(log({ ...event, error: { ...event.error, source: 'downstream_response' }, prompt_archive: { ...event.prompt_archive, error_digest: nextDigest } }))
  await page.waitForFunction(index => window.__calls.length === 3 && window.__calls[index].signal.aborted, oldError)
  assert.equal(await page.evaluate(() => window.__calls[2].url), `${inputUrl}?part=error_raw&digest=${nextDigest}`)
  await respond(2, 200, full('current error'))
  const error = failureRegion(dialog)
  assert.equal(await error.getByRole('region', { name: '网关错误原文内容' }).textContent(), 'current error')
  await respond(oldError, 200, full('stale error'))
  assert.match(await error.innerText(), /来源：网关响应/)
  assert.doesNotMatch(await error.innerText(), /stale error|上游错误原文/)
  await page.keyboard.press('Escape')
  await dialog.waitFor({ state: 'hidden' })
  // The input fetch is still in flight; the other two have already settled.
  await page.waitForFunction(index => window.__calls[index].signal.aborted, oldInput)
  await respond(oldInput, 401, { error: 'stale permissions' })
  await button.click()
  await page.waitForFunction(() => window.__calls.length === 5)
  const reopenedInput = await page.evaluate(url => window.__calls.findLastIndex(call => call.url === url), inputUrl)
  await respond(reopenedInput, 200, full(''))
  await archiveRegion(dialog).getByText('归档正文为空。').waitFor()
  assert.doesNotMatch(await dialog.innerText(), /current error|stale error/)
  assert.equal(await page.evaluate(() => localStorage.getItem('admin_key')), 'fixture-admin-key')
})
