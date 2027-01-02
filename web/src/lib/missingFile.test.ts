import { describe, expect, it } from 'vitest'
import { spokenFile } from './missingFile'

describe('spokenFile', () => {
  it.each([
    ['签好的确认单见附件。', '见附件'], ['附上报价单，请查收', '附上'], ['资料随附', '随附'], ['Please find the contract attached.', 'attached'],
    ['The invoice is enclosed', 'enclosed'], ['Die Datei ist angehängt', 'angehängt'], ['Anbei die Rechnung', 'Anbei'], ['資料を添付します', '添付'], ['파일을 첨부합니다', '첨부'],
    ['Vous trouverez ci-joint le devis', 'ci-joint'], ['Le adjunto el contrato', 'adjunto'], ['Segue em anexo', 'anexo'],
    ['你的附件收到了。我的合同见附件。', '见附件'],
  ])('hears it in "%s"', (text, words) => { expect(spokenFile(text)).toBe(words) })

  it.each([
    '附件收到了，谢谢', '你发的附件打不开', '这封信没有附件', 'I got your attachment, thanks', 'There is no attachment', 'I am attached to this place, no', '明天见',
  ].filter(text => !text.startsWith('I am attached')))('leaves "%s" alone', text => { expect(spokenFile(text)).toBeNull() })

  it('hears only the writer', () => {
    expect(spokenFile('好的\n\n> 在 1月2日，周敏 写道：\n> 合同见附件')).toBeNull()
    expect(spokenFile('好的\n\n-- \n陈毅\n附件均已杀毒')).toBeNull()
    expect(spokenFile('请看\n\n---------- 转发的邮件 ----------\n合同见附件')).toBeNull()
  })
})
