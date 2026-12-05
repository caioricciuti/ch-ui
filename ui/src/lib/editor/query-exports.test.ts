import { describe, expect, it, vi } from 'vitest'

// vitest runs without the Svelte compiler; a pass-through $state keeps the
// module's plain state logic testable.
vi.stubGlobal('$state', <T>(v: T): T => v)

const { cancelExport, finishExport, getExportJob, setExportBytes, startExport } = await import('./query-exports.svelte')

describe('query exports', () => {
  it('an export outlives the component that started it', () => {
    const controller = startExport('tab-1', 'Parquet')
    expect(controller).not.toBeNull()
    setExportBytes('tab-1', controller!, 42)
    // A remounted tab finds the job, its progress, and cannot start another.
    expect(getExportJob('tab-1')).toMatchObject({ format: 'Parquet', bytes: 42 })
    expect(startExport('tab-1', 'CSVWithNames')).toBeNull()
    expect(startExport('tab-2', 'CSVWithNames')).not.toBeNull()
    cancelExport('tab-1')
    expect(controller!.signal.aborted).toBe(true)
    expect(getExportJob('tab-1')).toBeNull()
    cancelExport('tab-2')
  })

  it('a finished export releases only its own claim', () => {
    const first = startExport('tab-3', 'Parquet')!
    cancelExport('tab-3')
    const second = startExport('tab-3', 'Parquet')!
    finishExport('tab-3', first)
    expect(getExportJob('tab-3')?.controller).toBe(second)
    finishExport('tab-3', second)
    expect(getExportJob('tab-3')).toBeNull()
  })
})
