// A mail that speaks of a file and has none, by the apps' rules (SendCheck.swift). Only the writer's own words count, and
// not those about a file somebody else sent.

const spoken = new RegExp([
  '见附件|見附件|附件[是为為中里裡]|附件|附檔|附上|附了|随信附|隨信附|随附|隨附|夹带|夾帶|添付|첨부',
  String.raw`\battach(?:ed|ing|ment|ments)?\b|\benclosed\b`,
  String.raw`\bangehängt\w*|\banhang\b|\banhänge\b|\bbeigefügt\w*|\banbei\b|\bim anhang\b`,
  String.raw`\badjunt[oa]s?\b|\badjuntamos\b`,
  String.raw`\bci-joint(?:e|s|es)?\b|\bpièces? jointes?\b|\ben pj\b`,
  String.raw`\banexos?\b|\banexei\b|\banexad[oa]s?\b|\banexamos\b`,
].join('|'), 'i')

const theirs = new RegExp([
  '(?:没有|没|無|无|沒有|不带|不帶|不用|不需要|不必)(?:任何)?附件|(?:你|您|你们|您们|贵司|对方|他|她)(?:的|发的|发来的|寄来的|給的|给的)?附件',
  '附件(?:我)?(?:已|已经|都|也)?(?:收到|看到|看了|看过|打开|打不开|下载|拆开)|(?:收到|看了|看过|打开|下载)(?:了)?(?:你|您)?(?:的)?附件',
  String.raw`\b(?:your|no|without|the) attachments?\b.*\b(?:you|received|got|opened|open|missing)\b|\b(?:your|no|without(?: an| any)?) attachments?\b|\b(?:received|got|opened|read|saw) (?:your|the|all) attach`,
  '添付(?:ファイル)?(?:を|は)?(?:受け取|拝見|確認し|なし)|添付なし|첨부(?:파일)?(?:을|를)? (?:받|확인했)',
  String.raw`\b(?:ihr|dein|euer|kein|ohne)\w* anh[aä]ng|\b(?:votre|vos|ta|sans) pièces? jointe|\b(?:tu|su|sin) (?:archivo )?adjunto|\b(?:seu|sem) anexo`,
].join('|'), 'i')

// spokenFile returns the words that speak of a file ("见附件"), or null.
export function spokenFile(body: string): string | null {
  // The signature and what is passed on come after the writer's words, and quoted lines are somebody else's.
  const own = body.split('\n-- \n')[0].split('---------- 转发的邮件 ----------')[0]
  for (const line of own.split('\n')) {
    if (line.startsWith('>')) continue
    for (const sentence of line.split(/(?<=[。！？!?；;])/)) {
      const found = theirs.test(sentence) ? null : spoken.exec(sentence)
      if (found) return found[0]
    }
  }
  return null
}
