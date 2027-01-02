import { describe, expect, it } from 'vitest'
import { correctionFor, qrCode } from './lib/qr'

/**
 * The QR code is read back the way a scanner reads one, by the tables of the standard (ISO/IEC 18004) rather than by the
 * module's own: the format and the version, the mask taken off, the codewords collected and dealt back into blocks. Each
 * block has to be a codeword of its Reed-Solomon code, which is what lets a scanner put right up to half as many damaged
 * codewords as the block has for correction.
 */

const formats = ['101010000010010', '101000100100101', '101111001111100', '101101101001011', '100010111111001', '100000011001110', '100111110010111', '100101010100000']
const versions: Record<number, string> = { 7: '000111110010010100', 8: '001000010110111100', 9: '001001101010011001', 10: '001010010011010011' }
// Level M: how many codewords of a block are correction, and how many data codewords each block holds.
const blocksOf: Record<number, [number, number[]]> = {
  1: [10, [16]], 2: [16, [28]], 3: [26, [44]], 4: [18, [32, 32]], 5: [24, [43, 43]], 6: [16, [27, 27, 27, 27]], 7: [18, [31, 31, 31, 31]],
  8: [22, [38, 38, 39, 39]], 9: [22, [36, 36, 36, 37, 37]], 10: [26, [43, 43, 43, 43, 44]],
}
const alignment: Record<number, number[]> = {
  1: [], 2: [6, 18], 3: [6, 22], 4: [6, 26], 5: [6, 30], 6: [6, 34], 7: [6, 22, 38], 8: [6, 24, 42], 9: [6, 26, 46], 10: [6, 28, 50],
}
const maskRules: ((row: number, column: number) => boolean)[] = [
  (i, j) => (i + j) % 2 === 0,
  (i) => i % 2 === 0,
  (_i, j) => j % 3 === 0,
  (i, j) => (i + j) % 3 === 0,
  (i, j) => (Math.floor(i / 2) + Math.floor(j / 3)) % 2 === 0,
  (i, j) => ((i * j) % 2) + ((i * j) % 3) === 0,
  (i, j) => (((i * j) % 2) + ((i * j) % 3)) % 2 === 0,
  (i, j) => (((i + j) % 2) + ((i * j) % 3)) % 2 === 0,
]

const powers: number[] = []
for (let i = 0, value = 1; i < 255; i++) {
  powers.push(value)
  value = value & 0x80 ? (value << 1) ^ 0x11d : value << 1
}
const times = (a: number, power: number) => (a === 0 ? 0 : powers[(powers.indexOf(a) + power) % 255])

function read(code: boolean[][]): { version: number; text: string } {
  const size = code.length
  const version = (size - 17) / 4
  const at = (row: number, column: number) => (code[row][column] ? 1 : 0)

  const near = [0, 1, 2, 3, 4, 5, 7, 8].map((column) => at(8, column)).join('') + [7, 5, 4, 3, 2, 1, 0].map((row) => at(row, 8)).join('')
  const far = [1, 2, 3, 4, 5, 6, 7].map((back) => at(size - back, 8)).join('') + [8, 7, 6, 5, 4, 3, 2, 1].map((back) => at(8, size - back)).join('')
  expect(far).toBe(near)
  const mask = formats.indexOf(near)
  expect(mask).toBeGreaterThanOrEqual(0)

  const taken = code.map((row) => row.map(() => false))
  const take = (top: number, bottom: number, left: number, right: number) => {
    for (let row = Math.max(0, top); row <= Math.min(size - 1, bottom); row++) for (let column = Math.max(0, left); column <= Math.min(size - 1, right); column++) taken[row][column] = true
  }
  take(0, 8, 0, 8)
  take(0, 8, size - 8, size - 1)
  take(size - 8, size - 1, 0, 8)
  take(6, 6, 0, size - 1)
  take(0, size - 1, 6, 6)
  for (const row of alignment[version]) {
    for (const column of alignment[version]) {
      if ((row === 6 && column === 6) || (row === 6 && column === size - 7) || (row === size - 7 && column === 6)) continue
      take(row - 2, row + 2, column - 2, column + 2)
      expect([at(row, column), at(row, column + 1), at(row, column + 2)]).toEqual([1, 0, 1])
    }
  }
  if (version >= 7) {
    take(0, 5, size - 11, size - 9)
    take(size - 11, size - 9, 0, 5)
    let written = ''
    for (let bit = 17; bit >= 0; bit--) written += at(Math.floor(bit / 3), size - 11 + (bit % 3))
    expect(written).toBe(versions[version])
  }

  let bits = ''
  let up = true
  for (let right = size - 1; right > 0; right -= 2, up = !up) {
    if (right === 6) right--
    for (let step = 0; step < size; step++) {
      const row = up ? size - 1 - step : step
      for (const column of [right, right - 1]) if (!taken[row][column]) bits += code[row][column] !== maskRules[mask](row, column) ? 1 : 0
    }
  }
  const [correction, lengths] = blocksOf[version]
  const total = lengths.reduce((sum, length) => sum + length + correction, 0)
  expect(Math.floor(bits.length / 8)).toBe(total)
  const words = Array.from({ length: total }, (_, index) => parseInt(bits.slice(index * 8, index * 8 + 8), 2))
  const blocks: number[][] = lengths.map(() => [])
  let next = 0
  for (let index = 0; index < Math.max(...lengths); index++) lengths.forEach((length, block) => index < length && blocks[block].push(words[next++]))
  for (let index = 0; index < correction; index++) for (const block of blocks) block.push(words[next++])
  for (const block of blocks) {
    const wrong = Array.from({ length: correction }, (_, root) => block.reduce((sum, word) => times(sum, root) ^ word, 0)).filter((syndrome) => syndrome !== 0)
    expect(wrong).toEqual([])
  }

  const data = blocks.flatMap((block, index) => block.slice(0, lengths[index]))
  const stream = data.map((word) => word.toString(2).padStart(8, '0')).join('')
  expect(stream.slice(0, 4)).toBe('0100')
  const start = version < 10 ? 12 : 20
  const length = parseInt(stream.slice(4, start), 2)
  const text = Array.from({ length }, (_, index) => parseInt(stream.slice(start + index * 8, start + index * 8 + 8), 2))
  return { version, text: new TextDecoder().decode(new Uint8Array(text)) }
}

describe('the QR code of an otpauth address', () => {
  it('works out the correction the standard’s well-known example has', () => {
    // "HELLO WORLD" at 1-M.
    expect(correctionFor([32, 91, 11, 120, 209, 114, 220, 77, 67, 64, 236, 17, 236, 17, 236, 17], 10)).toEqual([196, 35, 39, 119, 235, 215, 231, 226, 93, 23])
  })

  it('reads back as the address', () => {
    const address = 'otpauth://totp/NexusMail:mail.example.com%3A8443?secret=JBSWY3DPEHPK3PXPJBSWY3DPEHPK3PXP&issuer=NexusMail&algorithm=SHA1&digits=6&period=30'
    expect(read(qrCode(address)!)).toEqual({ version: 8, text: address })
  })

  it('reads back at the most each version holds, and in the next version one byte later', () => {
    const most = [14, 26, 42, 62, 84, 106, 122, 152, 180, 213]
    most.forEach((length, index) => {
      const text = `é${'k'.repeat(length - 2)}`
      expect(read(qrCode(text)!)).toEqual({ version: index + 1, text })
      const longer = qrCode(`${text}k`)
      if (index === most.length - 1) expect(longer).toBeNull()
      else expect(longer!.length).toBe((index + 2) * 4 + 17)
    })
  })
})
