import { describe, it, expect } from 'vitest'
import { detectQueryParams, isParamValueMissing, paramDefaultsToSave, parseSavedParams, statementParams } from './query-params'

describe('statementParams', () => {
  it('binds each statement from the values checked at launch, not the live fields', () => {
    const live: Record<string, string> = { id: '1', day: '2026-01-01' }
    const launched = { ...live }
    live.id = ''
    live.day = '2027-01-01'
    expect(statementParams('SELECT {id:UInt64}', launched)).toEqual({ id: '1' })
    expect(statementParams('SELECT {day:Date}, {id:UInt64}', launched)).toEqual({ day: '2026-01-01', id: '1' })
    expect(statementParams('SELECT 1', launched)).toBeUndefined()
  })
})

describe('detectQueryParams', () => {
  it('returns nothing for an empty or parameterless query', () => {
    expect(detectQueryParams('')).toEqual([])
    expect(detectQueryParams('SELECT 1')).toEqual([])
  })

  it('extracts name and type, ignoring whitespace', () => {
    expect(detectQueryParams('SELECT * FROM t WHERE id = { id : UInt64 }')).toEqual([
      { name: 'id', type: 'UInt64' },
    ])
  })

  it('keeps parametric types intact', () => {
    expect(detectQueryParams('SELECT {ids:Array(UInt32)}, {amount:Decimal(10, 2)}')).toEqual([
      { name: 'ids', type: 'Array(UInt32)' },
      { name: 'amount', type: 'Decimal(10, 2)' },
    ])
  })

  it('returns each name once, first type wins, in first-seen order', () => {
    expect(detectQueryParams('SELECT {b:String}, {a:Int8}, {b:UInt8}')).toEqual([
      { name: 'b', type: 'String' },
      { name: 'a', type: 'Int8' },
    ])
  })

  it('does not match identifiers that start with a digit', () => {
    expect(detectQueryParams("SELECT '{1x:String}'")).toEqual([])
  })

  it('gives the same answer on repeated calls (regex state is reset)', () => {
    const sql = 'SELECT {x:UInt8}'
    expect(detectQueryParams(sql)).toEqual(detectQueryParams(sql))
  })

  it('ignores parameters inside strings and comments', () => {
    const sql = "SELECT '{a:String}', $${b:String}$$ -- {c:Int8}\n/* {d:Int8} */ , {e:UInt8}"
    expect(detectQueryParams(sql)).toEqual([{ name: 'e', type: 'UInt8' }])
  })
})

describe('saved parameter defaults', () => {
  it('parses stored JSON and ignores junk', () => {
    expect(parseSavedParams('{"a":"1","b":2}')).toEqual({ a: '1', b: '2' })
    expect(parseSavedParams('')).toEqual({})
    expect(parseSavedParams(null)).toEqual({})
    expect(parseSavedParams('[1]')).toEqual({})
    expect(parseSavedParams('{bad')).toEqual({})
  })

  it('never replaces a stored default with an empty value', () => {
    expect(paramDefaultsToSave(['a', 'b', 'c'], { a: 'new', b: '  ' }, { b: 'kept', d: 'gone' })).toEqual({
      a: 'new',
      b: 'kept',
    })
  })
})

describe('isParamValueMissing', () => {
  it('lets a String parameter bind the empty string', () => {
    for (const type of ['String', 'Nullable(String)', 'LowCardinality(String)', 'LowCardinality(Nullable(String))']) {
      expect(isParamValueMissing({ name: 'q', type }, '')).toBe(false)
      expect(isParamValueMissing({ name: 'q', type }, undefined)).toBe(false)
    }
  })

  it('still requires a value for other types', () => {
    expect(isParamValueMissing({ name: 'n', type: 'UInt64' }, '')).toBe(true)
    expect(isParamValueMissing({ name: 'n', type: 'UInt64' }, '  ')).toBe(true)
    expect(isParamValueMissing({ name: 'n', type: 'UInt64' }, undefined)).toBe(true)
    expect(isParamValueMissing({ name: 'a', type: 'Array(String)' }, '')).toBe(true)
    expect(isParamValueMissing({ name: 'f', type: 'FixedString(3)' }, '')).toBe(true)
    expect(isParamValueMissing({ name: 'n', type: 'UInt64' }, '1')).toBe(false)
  })
})
