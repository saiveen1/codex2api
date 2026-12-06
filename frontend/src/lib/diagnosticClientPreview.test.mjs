import assert from 'node:assert/strict'
import test from 'node:test'
import { getDiagnosticClientPreview } from './diagnosticClientPreview.ts'

const preview = body => getDiagnosticClientPreview(JSON.stringify(body), 'utf-8')

function inputFile(filename, file_data = 'data:application/octet-stream;base64,FILE_DATA_SENTINEL') {
  return { type: 'input_file', filename, file_data }
}

test('Responses uses archived input, model, explicit effort and compact tool types', () => {
  const result = preview({
    model: 'vendor/client-model:free',
    reasoning: { effort: 'minimal' },
    input: '  Summarize this.\n Next steps?  ',
    instructions: 'SYSTEM_SENTINEL',
    headers: { Authorization: 'HEADER_SENTINEL' },
    tools: [
      ...Array.from({ length: 20 }, () => ({ type: 'function', name: 'NAME_SENTINEL', description: 'SCHEMA_SENTINEL' })),
      { type: 'web_search' },
    ],
  })
  assert.deepEqual(result, {
    status: 'ready', request: 'Summarize this. Next steps?', model: 'vendor/client-model:free', effort: 'minimal',
    tools: [{ type: 'function', count: 20 }, { type: 'web_search', count: 1 }], files: [], clipped: false,
  })
})

test('nested and flat response.create previews use only explicit client values', () => {
  assert.equal(preview({ type: 'response.create', model: 'flat-model', input: 'Flat request' }).request, 'Flat request')
  const nested = preview({
    type: 'response.create', model: 'outer-model', input: 'Outer request',
    response: { model: 'nested-model', input: [{ role: 'user', content: 'Nested request' }], reasoning: { effort: 'high' } },
  })
  assert.equal(nested.request, 'Nested request')
  assert.equal(nested.model, 'nested-model')
  assert.equal(nested.effort, 'high')
  assert.equal(preview({ type: 'response.create', model: 'outer-model', response: { input: 'Hi' } }).model, 'outer-model')
  assert.equal(preview({ input: 'Hello', reasoning_effort: 'high' }).effort, undefined)
  assert.equal(preview({ type: 'response.failed', response: { input: 'Not a request event' } }).status, 'unsupported')
})

test('Responses picks the latest user text and actual file metadata, never attachment data or other roles', () => {
  const result = preview({ input: [
    { role: 'system', content: 'SYSTEM_SENTINEL' },
    { role: 'user', content: [{ type: 'input_text', text: 'Old request' }, inputFile('history.pdf')] },
    inputFile('standalone-history.pdf', 'data:application/pdf,inline'),
    { type: 'message', role: 'user', content: [
      { type: 'input_text', text: '分析这个附件' },
      inputFile('sample.ida'),
      { type: 'input_image', image_url: 'data:image/png;base64,IMAGE_SENTINEL', filename: 'image.png' },
      { type: 'input_text', text: '谢谢' },
    ] },
    { role: 'assistant', content: [inputFile('assistant.pdf'), { type: 'input_text', text: 'ASSISTANT_SENTINEL' }] },
    { type: 'function_call_output', role: 'user', content: 'TOOL_SENTINEL' },
    { role: 'tool', content: 'TOOL_SENTINEL' },
  ] })
  assert.equal(result.request, '分析这个附件 谢谢')
  assert.deepEqual(result.files, [{ filename: 'sample.ida', mime: 'application/octet-stream' }])
  assert.doesNotMatch(JSON.stringify(result), /SENTINEL|Old request|data:|image\.png|history\.pdf/)
})

test('standalone Responses file parts are scoped with neighboring input text', () => {
  const result = preview({ input: [
    inputFile('old.pdf'),
    { role: 'assistant', content: 'Previous response' },
    { type: 'input_text', text: 'Read the file' },
    { type: 'input_file', filename: 'new.pdf', file_url: 'data:application/pdf;base64,FILE_DATA_SENTINEL' },
  ] })
  assert.equal(result.request, 'Read the file')
  assert.deepEqual(result.files, [{ filename: 'new.pdf', mime: 'application/pdf' }])
})

test('a multi-megabyte inline CSV still yields the latest text, filename and MIME', () => {
  const csv = Buffer.from('2026-12-05,42,follow-up actions\n'.repeat(100_000)).toString('base64')
  const archive = JSON.stringify({ model: 'client-model', input: [
    { role: 'user', content: [inputFile('old.pdf', 'data:application/pdf;base64,JVBERg==')] },
    { role: 'assistant', content: 'Earlier response' },
    { role: 'user', content: [inputFile('metrics.csv', `data:text/csv;base64,${csv}`), { type: 'input_text', text: 'Summarize the latest CSV.' }] },
  ] })
  assert.ok(archive.length > 2 * 1024 * 1024)
  assert.deepEqual(getDiagnosticClientPreview(archive, 'utf-8'), {
    status: 'ready', request: 'Summarize the latest CSV.', model: 'client-model', effort: undefined,
    tools: [], files: [{ filename: 'metrics.csv', mime: 'text/csv' }], clipped: false,
  })
})

test('Chat reads text and nested files; a file-only latest message does not reuse older text', () => {
  const messages = [
    { role: 'user', content: 'Old prompt' },
    { role: 'user', content: [
      { type: 'file', file: { filename: 'résumé.txt', file_data: 'data:text/plain;charset=utf-8;base64,SECRET_DATA' } },
      { type: 'file', file: { filename: 'linked.pdf', file_data: 'https://example.invalid/FILE_URL' } },
    ] },
    { role: 'tool', content: 'TOOL_SENTINEL' },
  ]
  const fileOnly = preview({ messages })
  assert.equal(fileOnly.request, undefined)
  assert.deepEqual(fileOnly.files, [{ filename: 'résumé.txt', mime: 'text/plain' }, { filename: 'linked.pdf', mime: undefined }])
  assert.doesNotMatch(JSON.stringify(fileOnly), /SECRET_DATA|FILE_URL|Old prompt|TOOL_SENTINEL/)
  messages[1].content.push({ type: 'text', text: 'Read the files' })
  assert.equal(preview({ messages }).request, 'Read the files')
})

test('plain text is compact; binary, malformed and unknown bodies are never dumped', () => {
  assert.equal(getDiagnosticClientPreview('  普通文本\n   请求  ', 'utf-8').request, '普通文本 请求')
  assert.equal(preview('A JSON-encoded string').request, 'A JSON-encoded string')
  assert.deepEqual(getDiagnosticClientPreview(' \n\t', 'utf-8'), { status: 'empty' })
  assert.deepEqual(getDiagnosticClientPreview('AP+A/w==', 'base64'), { status: 'binary' })
  for (const body of [
    '{"input":"truncated credential', '[{"type":', '{"headers":{"Authorization":"SECRET"}}',
    'Authorization: Bearer SECRET', 'Bearer SECRET', 'sk-fake-key-abcdef', '-----BEGIN PRIVATE KEY-----',
    'data:application/octet-stream;base64,SECRET', '\u0000binary', 'opaque ' + 'x'.repeat(500),
  ]) {
    assert.deepEqual(getDiagnosticClientPreview(body, 'utf-8'), { status: 'unsupported' })
  }
})

test('display limits mark clipped summaries', () => {
  const request = 'x'.repeat(399)
  const clipped = preview({ input: request + '📄 tail' })
  assert.equal(clipped.request, request)
  assert.equal(clipped.clipped, true)
  assert.equal(getDiagnosticClientPreview('Some natural prose. '.repeat(40), 'utf-8').clipped, true)
  assert.equal(getDiagnosticClientPreview('这是纯文本问题。'.repeat(100), 'utf-8').clipped, true)

  const lists = preview({
    input: [{ role: 'user', content: Array.from({ length: 5 }, (_, i) => inputFile(`file-${i}.pdf`)) }],
    tools: ['function', 'web_search_preview', 'file_search', 'image_generation', 'code_interpreter'].map(type => ({ type })),
  })
  assert.equal(lists.files.length, 3)
  assert.equal(lists.tools.length, 4)
  assert.equal(lists.tools[1].type, 'web_search_preview')
  assert.equal(lists.clipped, true)
})
