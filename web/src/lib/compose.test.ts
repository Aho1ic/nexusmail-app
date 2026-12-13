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
