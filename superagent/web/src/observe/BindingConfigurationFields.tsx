import { Fragment } from 'react'
import type { BindingConfiguration } from '../workbench'

export default function BindingConfigurationFields({ binding, grouped = false }: {
  binding: BindingConfiguration; grouped?: boolean
}) {
  const { runtimeRef, config, configRevision, configChange } = binding
  const fields = [
    ['运行时', runtimeRef],
    ['模型', config.model || 'Agent 默认'],
    ['推理强度', config.effort || 'Agent 默认'],
    ['配置版本', configRevision],
  ]
  if (configChange?.status === 'outcome_unknown') {
    const field = configChange.field === 'model' ? '模型' : '推理强度'
    fields.push(['配置变更待确认', `${field} → ${configChange.value} · 正在核对实际值`])
  }
  const Group = grouped ? 'div' : Fragment
  return fields.map(([label, value]) => <Group key={label}><dt>{label}</dt><dd>{value}</dd></Group>)
}
