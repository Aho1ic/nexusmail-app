import { describe, expect, it } from 'vitest'
import { bodyWith, composePrefill, emailsOf } from './compose'
import type { Message } from '../types'

const base: Message = {
  id: 3, account_id: 1, direction: 'incoming', subject: '计划', sender: 'Ada <ada@example.com>', recipients: '',
  from: '["Ada <ada@example.com>"]', to: '["me@example.net"]', cc: '[]', bcc: '[]', snippet: 's', body_state: 'ready',
  received_at: 0, is_read: true, is_starred: false, has_attachments: false,
}

describe('compose prefill', () => {
  it('reads addresses from JSON lists and header strings', () => {
    expect(emailsOf('["A <a@x.example.com>","b@y.example.org"]')).toEqual(['a@x.example.com', 'b@y.example.org'])
    expect(emailsOf('Bob <bob@example.com>')).toEqual(['bob@example.com'])
    expect(emailsOf('[]')).toEqual([])
  })

  it('takes the address, never one written in the display name', () => {
    expect(emailsOf(JSON.stringify([`"'john@corp.example' via Support" <support@corp.example>`]))).toEqual(['support@corp.example'])
    expect(emailsOf(JSON.stringify(['"Ann <ann@old.example>" <ann@new.example>']))).toEqual(['ann@new.example'])
    expect(emailsOf(`'john@corp.example' via Support <support@corp.example>`)).toEqual(['support@corp.example'])
  })

  it('keeps every character of the part before the @', () => {
    expect(emailsOf(JSON.stringify(["O'Brien <o'brien@corp.example>", "o'neill@corp.example", 'a=b/c&d@corp.example']))).toEqual(["o'brien@corp.example", "o'neill@corp.example", 'a=b/c&d@corp.example'])
    expect(emailsOf("o'brien@corp.example, ann@corp.example")).toEqual(["o'brien@corp.example", 'ann@corp.example'])
  })

  it('answers exactly the people the message names', () => {
    const viaGroup = {
      ...base, from: JSON.stringify([`"'john@corp.example' via Support" <support@corp.example>`]),
      to: JSON.stringify(['"me@example.net (work)" <me@example.net>', "O'Brien <o'brien@corp.example>"]),
      cc: JSON.stringify(['"boss@else.example" <boss@corp.example>']),
    }
    const reply = composePrefill('reply', viaGroup, ['me@example.net'])
    expect([reply.to, reply.cc]).toEqual([['support@corp.example'], []])
    const all = composePrefill('replyAll', viaGroup, ['me@example.net'])
    expect([all.to, all.cc]).toEqual([['support@corp.example', "o'brien@corp.example"], ['boss@corp.example']])
  })

  it('adds one Re:/Fwd: and keeps a Chinese one as written', () => {
    expect(composePrefill('reply', { ...base, subject: 'RE:计划' }, []).subject).toBe('Re: 计划')
    expect(composePrefill('reply', { ...base, subject: '回复：计划' }, []).subject).toBe('回复：计划')
    expect(composePrefill('forward', { ...base, subject: 'FW: 计划' }, []).subject).toBe('Fwd: 计划')
    expect(composePrefill('forward', base, []).subject).toBe('Fwd: 计划')
  })

  it('answers its own sent mail to the original recipients', () => {
    const sent = { ...base, from: '["me@example.net"]', sender: 'me@example.net', to: '["bob@example.com"]' }
    expect(composePrefill('reply', sent, ['ME@example.net']).to).toEqual(['bob@example.com'])
  })

  it('writes nothing for an empty signature', () => {
    expect(bodyWith('   ')).toBe('')
    expect(bodyWith('Ada', 'tail')).toBe('\n\n-- \nAda\n\ntail')
  })
})
