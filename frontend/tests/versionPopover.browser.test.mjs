import assert from 'node:assert/strict'
import { after, before, test } from 'node:test'
import path from 'node:path'
import { fileURLToPath } from 'node:url'
import { build } from 'vite'
import react from '@vitejs/plugin-react'
import tailwindcss from '@tailwindcss/vite'
import { chromium } from 'playwright'

const root = fileURLToPath(new URL('../', import.meta.url))
let browser, script, css

before(async () => {
  const result = await build({
    configFile: false, root, logLevel: 'silent',
    plugins: [react(), tailwindcss(), {
      name: 'version-popover-harness', enforce: 'pre',
      resolveId(id) { if (id === 'virtual:version-popover-harness') return '\0version-popover-harness' },
      load(id) {
        if (id !== '\0version-popover-harness') return
        return `import React from 'react'; import {createRoot} from 'react-dom/client';
          import Layout from ${JSON.stringify(path.join(root, 'src/components/Layout.tsx'))};
          import {ToastProvider} from ${JSON.stringify(path.join(root, 'src/components/ToastProvider.tsx'))};
          import {BrandingProvider} from ${JSON.stringify(path.join(root, 'src/branding.tsx'))};
          import {ThemeProvider} from ${JSON.stringify(path.join(root, 'src/hooks/useTheme.tsx'))};
          import {MemoryRouter} from 'react-router-dom';
          import ${JSON.stringify(path.join(root, 'src/i18n.ts'))};
          import ${JSON.stringify(path.join(root, 'src/index.css'))};
          createRoot(document.getElementById('root')).render(
            React.createElement(MemoryRouter,null,React.createElement(ThemeProvider,null,React.createElement(BrandingProvider,null,
              React.createElement(ToastProvider,null,React.createElement(Layout,null,'Synthetic content'))))));`
      },
    }],
    resolve: { alias: { '@': path.join(root, 'src') } },
    define: { __APP_VERSION__: 'window.__buildVersion', 'process.env.NODE_ENV': '"production"' },
    build: {
      write: false, minify: false,
      rolldownOptions: { input: 'virtual:version-popover-harness' },
      lib: { entry: 'virtual:version-popover-harness', formats: ['iife'], name: 'VersionPopoverHarness' },
    },
  })
  const bundle = Array.isArray(result) ? result[0] : result
  script = bundle.output.find(item => item.type === 'chunk').code
  css = bundle.output.filter(item => item.type === 'asset' && item.fileName.endsWith('.css')).map(item => item.source).join('\n')
  browser = await chromium.launch({ headless: true, executablePath: process.env.CHROMIUM_PATH || undefined, args: ['--no-sandbox'] })
})

after(async () => { await browser?.close() })

async function fixture(t, version, { mobile = false, cached = false, backend = version, deploymentMode = 'docker', updateUnavailable = false, updateOverride = null } = {}) {
  const page = await browser.newPage({ viewport: mobile ? { width: 390, height: 844 } : { width: 1440, height: 1000 } })
  page.setDefaultTimeout(5_000)
  const errors = []
  page.on('pageerror', error => errors.push(error.message))
  t.after(() => assert.deepEqual(errors, []))
  t.after(() => page.close())
  await page.route('http://version-popover.test/**', route => route.fulfill({ contentType: 'text/html', body: '<!doctype html><div id="root"></div>' }))
  await page.goto('http://version-popover.test/')
  await page.evaluate(({ version, cached, backend, deploymentMode, updateUnavailable, updateOverride }) => {
    window.__buildVersion = version
    window.__updateRequests = []
    localStorage.setItem('lang', 'zh')
    if (cached) localStorage.setItem('codex2api_latest_release', JSON.stringify({ latest_version: '3.1.6', checkedAt: Date.now() }))
    window.fetch = async (url, options = {}) => {
      const { pathname, search } = new URL(String(url), location.origin)
      const method = options.method || 'GET'
      if (pathname === '/api/admin/system/update') window.__updateRequests.push({ method, search })
      if (method !== 'GET') throw new Error('Unexpected write in version check')
      let body = {}
      if (pathname === '/api/admin/health') body = { status: 'ok', build_version: backend }
      else if (pathname === '/api/admin/system/update') {
        if (updateUnavailable) return new Response(null, { status: 503 })
        body = {
          current_version: version,
          latest_version: '3.1.6',
          has_update: true,
          supported: version.startsWith('v'),
          runtime_os: 'linux',
          runtime_arch: 'amd64',
          mode: 'binary',
          build_type: backend === 'dev' ? 'dev' : backend.startsWith('v') ? 'release' : 'custom',
          deployment_mode: deploymentMode,
          release_name: 'v3.1.6',
          release_notes: '## 新增功能\n- 支持系统更新弹窗\n- 查看完整发布说明',
          release_url: 'https://example.test/releases/v3.1.6',
          ...updateOverride,
        }
      } else if (pathname === '/api/admin/keys') body = { keys: [{ id: 1 }] }
      return new Response(JSON.stringify(body), { headers: { 'Content-Type': 'application/json' } })
    }
  }, { version, cached, backend, deploymentMode, updateUnavailable, updateOverride })
  await page.addStyleTag({ content: css })
  await page.addScriptTag({ content: script })
  return page
}

function versionBadge(page, name) {
  return page.getByRole('button', { name, exact: true }).filter({ visible: true })
}

function updateModal(page) {
  return page.getByRole('dialog', { name: '系统更新', exact: true })
}

async function assertCustomBuild(page, badge, releaseURL) {
  const dot = badge.locator('span[aria-hidden="true"]')
  await badge.waitFor()
  assert.equal(await dot.count(), 0)
  await badge.click()
  const modal = updateModal(page)
  await modal.getByText('自定义构建', { exact: true }).first().waitFor()
  await modal.getByText('v3.1.6', { exact: true }).first().waitFor()
  assert.match(await modal.innerText(), /无法与上游发布版本比较/)
  assert.equal(await modal.getByRole('button', { name: '立即更新', exact: true }).count(), 0)
  assert.equal(await modal.getByText('有可用更新', { exact: true }).count(), 0)
  assert.equal(await modal.getByText('已是最新版本', { exact: true }).count(), 0)
  assert.equal(await modal.getByRole('link', { name: '发布页', exact: true }).getAttribute('href'), releaseURL)
  return modal
}

test('custom build modal has no update dot or action on desktop, including a cached release', async t => {
  for (const cached of [false, true]) {
    const page = await fixture(t, 'custom.abcdef1', { cached })
    const badge = versionBadge(page, 'custom.abcdef1')
    const modal = await assertCustomBuild(page, badge, 'https://example.test/releases/v3.1.6')
    await modal.getByText('支持系统更新弹窗', { exact: true }).waitFor()
    await page.keyboard.press('Escape')
    await page.locator('#version-details').waitFor({ state: 'detached' })
    assert.equal(await badge.locator('span[aria-hidden="true"]').count(), 0)
  }
})

test('old official frontend with custom backend never offers an update, even when force checking', async t => {
  for (const cached of [false, true]) {
    const page = await fixture(t, 'v3.1.5', { cached, backend: 'custom.abcdef1' })
    const badge = versionBadge(page, 'custom.abcdef1')
    const modal = await assertCustomBuild(page, badge, 'https://example.test/releases/v3.1.6')
    await modal.getByRole('button', { name: '检查更新', exact: true }).click()
    await page.waitForFunction(() => window.__updateRequests.some(req => req.method === 'GET' && req.search === '?force=1'))
    const toast = page.locator('[aria-live="polite"]').filter({ hasText: '无法与上游发布版本比较' })
    await toast.waitFor()
    assert.equal(await modal.getByRole('button', { name: '立即更新', exact: true }).count(), 0)
    await page.keyboard.press('Escape')
    await page.locator('#version-details').waitFor({ state: 'detached' })
    assert.equal(await badge.locator('span[aria-hidden="true"]').count(), 0)
  }
})

test('cached custom build retains the release link when modal metadata cannot be fetched', async t => {
  const page = await fixture(t, 'custom.abcdef1', { cached: true, updateUnavailable: true })
  const badge = versionBadge(page, 'custom.abcdef1')
  const modal = await assertCustomBuild(page, badge, 'https://github.com/james-6-23/codex2api/releases/tag/v3.1.6')
  await modal.getByRole('link', { name: '查看更新内容', exact: true }).waitFor()
  assert.deepEqual(await page.evaluate(() => window.__updateRequests), [{ method: 'GET', search: '' }])
})

test('mobile local build label opens the update modal without an update dot', async t => {
  const page = await fixture(t, 'local-20261002-1234-abc', { mobile: true, cached: true })
  const badge = versionBadge(page, '本地版本 2026-10-02 12:34')
  const modal = await assertCustomBuild(page, badge, 'https://example.test/releases/v3.1.6')
  await modal.getByRole('button', { name: '关闭', exact: true }).click()
  await page.locator('#version-details').waitFor({ state: 'detached' })
})

test('older official release displays an update dot, release notes, metadata and enabled update action', async t => {
  const page = await fixture(t, 'v3.1.5')
  const badge = versionBadge(page, 'v3.1.5')
  await badge.locator('span[aria-hidden="true"]').waitFor()
  assert.equal(await badge.locator('span[aria-hidden="true"]').count(), 1)
  await badge.click()
  const modal = updateModal(page)
  await modal.getByText('有可用更新', { exact: true }).waitFor()
  await modal.getByText('正式构建', { exact: true }).waitFor()
  await modal.getByText('Docker', { exact: true }).waitFor()
  await modal.getByText('linux/amd64', { exact: true }).waitFor()
  await modal.getByRole('heading', { name: '新增功能', exact: true }).waitFor()
  assert.equal(await modal.getByRole('button', { name: '立即更新', exact: true }).isEnabled(), true)
  assert.equal(await modal.getByText('自定义构建', { exact: true }).count(), 0)

  await modal.getByRole('button', { name: '检查更新', exact: true }).click()
  await page.waitForFunction(() => window.__updateRequests.some(req => req.method === 'GET' && req.search === '?force=1'))
  await page.getByText('发现可用更新 v3.1.6', { exact: true }).waitFor()
})

test('dev build stays idle until modal opens, then loads release notes on demand', async t => {
  const page = await fixture(t, 'dev', { deploymentMode: 'binary' })
  const badge = versionBadge(page, 'dev')
  await badge.waitFor()
  assert.deepEqual(await page.evaluate(() => window.__updateRequests), [])
  await badge.click()
  const modal = updateModal(page)
  await modal.getByText('开发构建', { exact: true }).first().waitFor()
  await modal.getByText('二进制', { exact: true }).waitFor()
  await modal.getByText('支持系统更新弹窗', { exact: true }).waitFor()
  assert.equal(await modal.getByRole('button', { name: '立即更新', exact: true }).count(), 0)
})

test('latest official Docker release shows up-to-date status instead of warning despite Docker caveat', async t => {
  const page = await fixture(t, 'v3.2.3', {
    deploymentMode: 'docker',
    updateOverride: {
      latest_version: '3.2.3',
      has_update: false,
      release_name: 'v3.2.3',
      release_url: 'https://example.test/releases/v3.2.3',
      warning: '检测到容器环境:在线更新只替换当前容器内的二进制,容器重建后会恢复为镜像自带版本,建议改用拉取新镜像的方式升级',
    },
  })
  const badge = page.getByRole('button', { name: 'v3.2.3', exact: true }).filter({ visible: true })
  await badge.waitFor()
  await badge.click()
  const modal = page.locator('#version-details')
  await modal.getByText('已是最新版本', { exact: true }).waitFor()
  assert.equal(await modal.getByText('警告', { exact: true }).count(), 0)
  await modal.getByText(/检测到容器环境/).waitFor()
})

test('update source failure without release metadata still shows warning status', async t => {
  const page = await fixture(t, 'v3.2.3', {
    deploymentMode: 'binary',
    updateOverride: {
      latest_version: '3.2.3',
      has_update: false,
      release_name: '',
      release_notes: '',
      release_url: '',
      warning: '更新源暂时不可用，已跳过本次自动检查',
    },
  })
  const badge = page.getByRole('button', { name: 'v3.2.3', exact: true }).filter({ visible: true })
  await badge.waitFor()
  await badge.click()
  const modal = page.locator('#version-details')
  await modal.getByText('警告', { exact: true }).waitFor()
  await modal.getByText('更新源暂时不可用，已跳过本次自动检查', { exact: true }).waitFor()
})
