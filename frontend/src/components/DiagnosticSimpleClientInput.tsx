import { useMemo } from 'react'
import { getDiagnosticClientPreview } from '../lib/diagnosticClientPreview'

const notices = {
  empty: '归档正文为空。',
  binary: '归档正文为二进制，原文请查看详细版。',
  unsupported: '无法生成预览，原文请查看详细版。',
}

export function DiagnosticSimpleClientInput({ text, encoding }: { text: string; encoding: 'utf-8' | 'base64' }) {
  const preview = useMemo(() => getDiagnosticClientPreview(text, encoding), [text, encoding])
  if (preview.status !== 'ready') return <p className="text-xs text-muted-foreground">{notices[preview.status]}</p>

  return (
    <div className="min-w-0 space-y-1.5 [overflow-wrap:anywhere]">
      {preview.request
        ? <p className="text-sm leading-relaxed">{preview.request}</p>
        : <p className="text-xs text-muted-foreground">未找到可预览的用户请求文字。</p>}
      {(preview.model || preview.effort || preview.tools.length > 0) && (
        <div className="flex flex-wrap gap-x-3 gap-y-1 text-xs text-muted-foreground">
          {preview.model && <span>模型：<code>{preview.model}</code></span>}
          {preview.effort && <span>推理强度：<code>{preview.effort}</code></span>}
          {preview.tools.length > 0 && <span>工具：{preview.tools.map(({ type, count }) => count > 1 ? `${type} ×${count}` : type).join('、')}</span>}
        </div>
      )}
      {preview.files.length > 0 && (
        <ul aria-label="附件" className="space-y-0.5 text-xs">
          {preview.files.map(({ filename, mime }, index) => (
            <li key={index} className="flex flex-wrap items-baseline gap-x-2">
              <span>{filename ?? '未命名附件'}</span>
              {mime && <code className="text-muted-foreground">{mime}</code>}
            </li>
          ))}
        </ul>
      )}
      {preview.clipped && <p className="text-xs text-muted-foreground">预览已截短，完整内容请查看详细版。</p>}
    </div>
  )
}
