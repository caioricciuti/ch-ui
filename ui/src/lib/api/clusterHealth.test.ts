import { describe, expect, it } from 'vitest'
import { grantStatements, remoteGrantStatement } from './clusterHealth'

describe('grantStatements', () => {
  it('writes one GRANT per table for the user', () => {
    expect(grantStatements(['system.disks', 'system.replicas'], 'restricted')).toBe(
      'GRANT SELECT ON system.disks TO `restricted`;\nGRANT SELECT ON system.replicas TO `restricted`;',
    )
  })

  it('escapes backticks and backslashes in the user name', () => {
    expect(grantStatements(['system.parts'], 'a`b\\c')).toBe('GRANT SELECT ON system.parts TO `a\\`b\\\\c`;')
  })
})

describe('remoteGrantStatement', () => {
  it('uses the grant as the server named it', () => {
    expect(remoteGrantStatement('READ ON REMOTE', 'restricted')).toBe('GRANT READ ON REMOTE TO `restricted`;')
    expect(remoteGrantStatement('REMOTE ON *.*', 'a`b')).toBe('GRANT REMOTE ON *.* TO `a\\`b`;')
  })
})
