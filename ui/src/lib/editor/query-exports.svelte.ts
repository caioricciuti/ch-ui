// Full-result exports in flight, one per tab. Like the query runs, it lives
// outside the editor component: a tab's component is destroyed on every tab
// switch while the download keeps going, and the remounted tab must still show
// its progress, offer Cancel, and refuse to start a second export.

import type { FullExportFormat } from '../api/stream'

export interface ExportJob {
  format: FullExportFormat
  bytes: number
  controller: AbortController
}

const jobs = $state<Record<string, ExportJob>>({})

export function getExportJob(tabId: string): ExportJob | null {
  return jobs[tabId] ?? null
}

/** Claims the tab for an export. Null when one is already running there. */
export function startExport(tabId: string, format: FullExportFormat): AbortController | null {
  if (jobs[tabId]) return null
  const controller = new AbortController()
  jobs[tabId] = { format, bytes: 0, controller }
  return controller
}

export function setExportBytes(tabId: string, controller: AbortController, bytes: number): void {
  const job = jobs[tabId]
  if (job?.controller === controller) job.bytes = bytes
}

/** Releases the tab once the export it started has ended. */
export function finishExport(tabId: string, controller: AbortController): void {
  if (jobs[tabId]?.controller === controller) delete jobs[tabId]
}

export function cancelExport(tabId: string): void {
  jobs[tabId]?.controller.abort()
  delete jobs[tabId]
}

export function cancelAllExports(): void {
  for (const tabId of Object.keys(jobs)) cancelExport(tabId)
}
