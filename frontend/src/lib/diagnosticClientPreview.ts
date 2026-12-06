const MAX_PLAIN_CHARS = 16 * 1024
const MAX_REQUEST_CHARS = 400
const MAX_FILES = 3
const MAX_TOOL_TYPES = 4

interface PreviewFile {
  filename?: string
  mime?: string
}

interface ReadyPreview {
  status: 'ready'
  request?: string
  model?: string
  effort?: string
  tools: { type: string; count: number }[]
  files: PreviewFile[]
  clipped: boolean
}

type ClientPreview = ReadyPreview | { status: 'empty' | 'binary' | 'unsupported' }

function record(value: unknown): Record<string, unknown> | undefined {
  return value && typeof value === 'object' && !Array.isArray(value) ? value as Record<string, unknown> : undefined
}

function identifier(value: unknown) {
  if (typeof value !== 'string' || value.length > 96 || value.includes('://')) return undefined
  return /^[a-z\d][a-z\d._:/-]*$/i.test(value) ? value : undefined
}

function ready(): ReadyPreview {
  return { status: 'ready', tools: [], files: [], clipped: false }
}

function setText(preview: ReadyPreview, value: unknown) {
  if (typeof value !== 'string') return
  const text = value.trim().replace(/\s+/g, ' ')
  if (!text) return
  if (text.length > MAX_REQUEST_CHARS) preview.clipped = true
  preview.request = text.slice(0, MAX_REQUEST_CHARS).replace(/[\uD800-\uDBFF]$/, '').trimEnd()
}

function addFile(preview: ReadyPreview, part: Record<string, unknown>) {
  if (part.type !== 'input_file' && part.type !== 'file') return
  const nested = record(part.file)
  const name = part.filename ?? nested?.filename
  const filename = typeof name === 'string' && name.length <= 120 && !/[/\\:\x00-\x1F\x7F]/.test(name)
    ? name.trim() || undefined
    : undefined
  // Only inspect the Data URL header; do not return its parameters, data, or any URL.
  const data = part.file_data ?? nested?.file_data ?? part.file_url ?? nested?.file_url
  const mime = typeof data === 'string'
    ? /^data:([a-z\d!#$&^_.+-]{1,64}\/[a-z\d!#$&^_.+-]{1,64})(?:;[^,\r\n]{0,120})?,/i.exec(data)?.[1]
    : undefined
  if (!filename && !mime) return
  if (preview.files.length < MAX_FILES) preview.files.push({ filename, mime })
  else preview.clipped = true
}

function summarizeContent(preview: ReadyPreview, content: unknown) {
  if (!Array.isArray(content)) return setText(preview, content)
  const text: string[] = []
  for (const value of content) {
    const part = record(value)
    if (!part) continue
    if ((part.type === 'input_text' || part.type === 'text') && typeof part.text === 'string') text.push(part.text)
    addFile(preview, part)
  }
  setText(preview, text.join(' '))
}

function isStandalonePart(value: unknown) {
  const item = record(value)
  return item && item.role === undefined && (item.type === 'input_text' || item.type === 'input_file'
    || item.type === 'file' || item.type === 'input_image')
}

function summarizeItems(preview: ReadyPreview, items: unknown[], responses: boolean) {
  for (let i = items.length - 1; i >= 0; i--) {
    const item = record(items[i])
    if (item?.role === 'user' && (item.type === undefined || item.type === 'message')) {
      return summarizeContent(preview, item.content)
    }
    if (responses && isStandalonePart(item)) {
      // Contiguous standalone input parts are separate from earlier messages.
      let start = i
      while (start > 0 && isStandalonePart(items[start - 1])) start--
      return summarizeContent(preview, items.slice(start, i + 1))
    }
  }
}

function summarizeTools(preview: ReadyPreview, tools: unknown) {
  if (!Array.isArray(tools)) return
  const shown = new Map<string, ReadyPreview['tools'][number]>()
  for (const raw of tools) {
    const type = identifier(record(raw)?.type)
    if (!type) continue
    const tool = shown.get(type)
    if (tool) tool.count++
    else if (shown.size >= MAX_TOOL_TYPES) preview.clipped = true
    else shown.set(type, { type, count: 1 })
  }
  preview.tools = [...shown.values()]
}

function plainPreview(text: string): ClientPreview {
  if (text.length > MAX_PLAIN_CHARS) return { status: 'unsupported' }
  text = text.trim()
  if (!text) return { status: 'empty' }
  // Unknown structured data, headers, and opaque tokens are not plain user prose.
  if (/^(?:[{["<]|data:|https?:\/\/|(?:bearer|basic)\s|sk-[\w-]{8,}|eyJ[\w-]+\.|-----begin )/i.test(text)
    || /(?:^|[\r\n])[ \t]*(?:authorization|proxy-authorization|(?:set-)?cookie|(?:x[-_])?api[-_]?key|(?:access|refresh)[-_]?token|client[-_]?secret|password)[ \t]*[:=]/i.test(text)
    || /[\x00-\x08\x0B\x0C\x0E-\x1F\x7F]|[!-~]{100}|^[a-z\d+/_-]{12,}={1,2}$/i.test(text)) {
    return { status: 'unsupported' }
  }
  const preview = ready()
  setText(preview, text)
  return preview
}

/** Project the already loaded, archived client ingress into a small display-only preview. */
export function getDiagnosticClientPreview(text: string, encoding: 'utf-8' | 'base64'): ClientPreview {
  if (!text) return { status: 'empty' }
  if (encoding === 'base64') return { status: 'binary' }

  // Parse the archive even when an inline attachment makes it large. Only the
  // projected fields below survive; file contents never enter the preview.
  let payload: unknown
  try {
    payload = JSON.parse(text)
  } catch {
    return plainPreview(text)
  }
  if (typeof payload === 'string') return plainPreview(payload)
  const root = record(payload)
  if (!root) return { status: 'unsupported' }
  const create = root.type === 'response.create'
  const request = create ? record(root.response) ?? root : root
  const input = request.input ?? root.input
  const messages = request.messages ?? root.messages
  if (!create && typeof input !== 'string' && !Array.isArray(input) && !Array.isArray(messages)) {
    return { status: 'unsupported' }
  }

  const preview = ready()
  preview.model = identifier(request.model ?? root.model)
  preview.effort = identifier(record(request.reasoning ?? root.reasoning)?.effort)
  if (typeof input === 'string') setText(preview, input)
  else if (Array.isArray(input)) summarizeItems(preview, input, true)
  else if (Array.isArray(messages)) summarizeItems(preview, messages, false)
  summarizeTools(preview, request.tools ?? root.tools)
  return preview
}
