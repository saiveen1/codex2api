import { useId } from 'react'
import { useTranslation } from 'react-i18next'
import { Select } from './ui/select'
import { bindCodexPreset, presetSystemOptions, readCodexPreset } from '../lib/codexPresetSystem'

export default function CodexPresetSystemSelect({ binding, onChange }: { binding: string; onChange: (binding: string) => void }) {
  const { t } = useTranslation()
  const id = useId()
  const { kind, system } = readCodexPreset(binding)
  return (
    <div className="inline-flex items-center gap-2 text-sm">
      <label htmlFor={id}>{t('settings.codexUAPresetSystem')}</label>
      <Select id={id} className="w-auto" value={system}
        onValueChange={value => onChange(bindCodexPreset(kind, value))}
        options={[{ value: '', label: t('settings.codexUAPresetSystemAuto') }, ...presetSystemOptions(kind)]} />
    </div>
  )
}
