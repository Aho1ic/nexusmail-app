/**
 * A QR code (ISO/IEC 18004, model 2) for the authenticator's otpauth address. It is drawn in the page because the
 * address holds the new secret, so no service that draws them may see it.
 *
 * Only what that address needs is here: bytes, error correction level M (about 15% of the code may be damaged), and
 * versions 1 to 10, up to 213 bytes.
 */

const lastVersion = 10
// Level M, by version: every codeword of the code, how many of a block's are error correction, and its blocks.
const codewordCount = [0, 26, 44, 70, 100, 134, 172, 196, 242, 292, 346]
const correctionPerBlock = [0, 10, 16, 26, 18, 24, 16, 18, 22, 22, 26]
const blockCount = [0, 1, 1, 1, 2, 2, 4, 4, 4, 5, 5]

type Grid = boolean[][]

/** qrCode is the code's modules, row by row, true for a dark one; null when the text is too long for one. */
export function qrCode(text: string): Grid | null {
  const bytes = Array.from(new TextEncoder().encode(text))
  let version = 1
  while (version <= lastVersion && bytes.length > capacity(version)) version++
  if (version > lastVersion) return null

  const size = version * 4 + 17
  const dark: Grid = Array.from({ length: size }, () => Array<boolean>(size).fill(false))
  // fixed marks the modules that say how to read the code; the data goes round them and no mask is laid on them.
  const fixed: Grid = Array.from({ length: size }, () => Array<boolean>(size).fill(false))
  drawPatterns(dark, fixed, version)
  drawFormat(dark, 0, fixed)
  drawCodewords(dark, fixed, interleave(dataCodewords(bytes, version), version))

  // Any mask can be read; the standard takes the one whose result is easiest on a scanner.
  let best = dark
  let lowest = Infinity
  for (let mask = 0; mask < 8; mask++) {
    const masked = dark.map((row, y) => row.map((on, x) => (!fixed[y][x] && masks[mask](x, y) ? !on : on)))
    drawFormat(masked, mask)
    const score = penalty(masked)
    if (score < lowest) {
      best = masked
      lowest = score
    }
  }
  return best
}

function dataLength(version: number): number {
  return codewordCount[version] - correctionPerBlock[version] * blockCount[version]
}

/** lengthBits is how many bits say how long the text is. */
function lengthBits(version: number): number {
  return version < 10 ? 8 : 16
}

/** capacity is how many bytes of text a version holds after the four bits of the mode and the length. */
function capacity(version: number): number {
  return Math.floor((dataLength(version) * 8 - 4 - lengthBits(version)) / 8)
}

/** dataCodewords is the text as the standard packs it: byte mode, its length, the bytes, an end and the padding. */
function dataCodewords(bytes: number[], version: number): number[] {
  const bits: number[] = []
  const put = (value: number, length: number) => {
    for (let bit = length - 1; bit >= 0; bit--) bits.push((value >>> bit) & 1)
  }
  put(0b0100, 4)
  put(bytes.length, lengthBits(version))
  for (const byte of bytes) put(byte, 8)
  const total = dataLength(version) * 8
  put(0, Math.min(4, total - bits.length))
  put(0, (8 - (bits.length % 8)) % 8)
  for (let pad = 0xec; bits.length < total; pad ^= 0xec ^ 0x11) put(pad, 8)
  const words: number[] = []
  for (let at = 0; at < bits.length; at += 8) words.push(bits.slice(at, at + 8).reduce((word, bit) => (word << 1) | bit, 0))
  return words
}

/** multiply is the product in the field GF(2^8) with the standard's polynomial, 0x11d. */
function multiply(a: number, b: number): number {
  let product = 0
  for (let bit = 7; bit >= 0; bit--) {
    product = (product << 1) ^ ((product >>> 7) * 0x11d)
    product ^= ((b >>> bit) & 1) * a
  }
  return product
}

/** correctionFor is a block's Reed-Solomon codewords: the remainder of its data by the generator of that degree. */
export function correctionFor(data: number[], degree: number): number[] {
  // The generator is the product of (x - 2^i) for i below the degree, without its leading 1.
  const generator = Array<number>(degree).fill(0)
  generator[degree - 1] = 1
  let root = 1
  for (let i = 0; i < degree; i++) {
    for (let j = 0; j < degree; j++) generator[j] = multiply(generator[j], root) ^ (j + 1 < degree ? generator[j + 1] : 0)
    root = multiply(root, 2)
  }
  const remainder = Array<number>(degree).fill(0)
  for (const word of data) {
    const factor = word ^ remainder[0]
    remainder.shift()
    remainder.push(0)
    for (let i = 0; i < degree; i++) remainder[i] ^= multiply(generator[i], factor)
  }
  return remainder
}

/**
 * interleave cuts the data into blocks, corrects each by itself and deals them out in turns, so that a stain takes a
 * little from every block. The last blocks hold one codeword more where the version does not divide evenly.
 */
function interleave(data: number[], version: number): number[] {
  const blocks = blockCount[version]
  const degree = correctionPerBlock[version]
  const short = Math.floor(data.length / blocks)
  const long = data.length % blocks
  const parts: number[][] = []
  for (let block = 0, at = 0; block < blocks; block++) {
    const length = short + (block >= blocks - long ? 1 : 0)
    parts.push(data.slice(at, at + length))
    at += length
  }
  const corrections = parts.map((part) => correctionFor(part, degree))
  const words: number[] = []
  for (let i = 0; i <= short; i++) for (const part of parts) if (i < part.length) words.push(part[i])
  for (let i = 0; i < degree; i++) for (const correction of corrections) words.push(correction[i])
  return words
}

/** drawPatterns draws what tells a scanner where the code is, how it lies and which version it is. */
function drawPatterns(dark: Grid, fixed: Grid, version: number): void {
  const size = dark.length
  const set = (x: number, y: number, on: boolean) => {
    if (x < 0 || y < 0 || x >= size || y >= size) return
    dark[y][x] = on
    fixed[y][x] = true
  }
  for (let i = 0; i < size; i++) {
    set(6, i, i % 2 === 0)
    set(i, 6, i % 2 === 0)
  }
  // Three of the corners have a finder, with a light line round it.
  for (const [cx, cy] of [[3, 3], [size - 4, 3], [3, size - 4]]) {
    for (let dy = -4; dy <= 4; dy++) {
      for (let dx = -4; dx <= 4; dx++) {
        const ring = Math.max(Math.abs(dx), Math.abs(dy))
        set(cx + dx, cy + dy, ring !== 2 && ring !== 4)
      }
    }
  }
  const lines = version === 1 ? [] : version < 7 ? [6, size - 7] : [6, (size - 1) / 2, size - 7]
  for (const cy of lines) {
    for (const cx of lines) {
      if ((cx === 6 && cy === 6) || (cx === 6 && cy === size - 7) || (cx === size - 7 && cy === 6)) continue
      for (let dy = -2; dy <= 2; dy++) for (let dx = -2; dx <= 2; dx++) set(cx + dx, cy + dy, Math.max(Math.abs(dx), Math.abs(dy)) !== 1)
    }
  }
  if (version < 7) return
  const bits = withCheck(version, 0x1f25, 12)
  for (let i = 0; i < 18; i++) {
    const on = ((bits >>> i) & 1) === 1
    const near = Math.floor(i / 3)
    const far = size - 11 + (i % 3)
    set(far, near, on)
    set(near, far, on)
  }
}

/** drawFormat writes the correction level and the mask, twice. With `fixed` it also takes their places. */
function drawFormat(dark: Grid, mask: number, fixed?: Grid): void {
  const size = dark.length
  // Level M is written as 00, so the mask is all there is; the last mask keeps the bits from all being light.
  const bits = withCheck(mask, 0x537, 10) ^ 0x5412
  const set = (x: number, y: number, on: boolean) => {
    dark[y][x] = on
    if (fixed) fixed[y][x] = true
  }
  for (let i = 0; i < 15; i++) {
    const on = ((bits >>> i) & 1) === 1
    if (i < 6) set(8, i, on)
    else if (i < 8) set(8, i + 1, on)
    else if (i === 8) set(7, 8, on)
    else set(14 - i, 8, on)
    if (i < 8) set(size - 1 - i, 8, on)
    else set(8, size - 15 + i, on)
  }
  set(8, size - 8, true)
}

/** withCheck puts a BCH remainder of `length` bits after a value, so a scanner can read it when part is damaged. */
function withCheck(value: number, polynomial: number, length: number): number {
  let rest = value
  for (let i = 0; i < length; i++) rest = (rest << 1) ^ ((rest >>> (length - 1)) * polynomial)
  return (value << length) | rest
}

/** drawCodewords fills the free modules in the standard's order: pairs of columns from the right, up and down in turn. */
function drawCodewords(dark: Grid, fixed: Grid, words: number[]): void {
  const size = dark.length
  let at = 0
  for (let right = size - 1; right >= 1; right -= 2) {
    // The column of the timing pattern is passed over.
    if (right === 6) right = 5
    const upward = ((right + 1) & 2) === 0
    for (let step = 0; step < size; step++) {
      const y = upward ? size - 1 - step : step
      for (const x of [right, right - 1]) {
        if (fixed[y][x] || at >= words.length * 8) continue
        dark[y][x] = ((words[at >>> 3] >>> (7 - (at & 7))) & 1) === 1
        at++
      }
    }
  }
}

/** masks are the eight patterns of modules that may be turned over. */
const masks: ((x: number, y: number) => boolean)[] = [
  (x, y) => (x + y) % 2 === 0,
  (_x, y) => y % 2 === 0,
  (x) => x % 3 === 0,
  (x, y) => (x + y) % 3 === 0,
  (x, y) => (Math.floor(x / 3) + Math.floor(y / 2)) % 2 === 0,
  (x, y) => ((x * y) % 2) + ((x * y) % 3) === 0,
  (x, y) => (((x * y) % 2) + ((x * y) % 3)) % 2 === 0,
  (x, y) => (((x + y) % 2) + ((x * y) % 3)) % 2 === 0,
]

/**
 * penalty is the standard's score of what is hard on a scanner: long runs of one colour, blocks of four, anything that
 * looks like a finder, and too much of either colour.
 */
function penalty(dark: Grid): number {
  const size = dark.length
  let score = 0
  const rows = dark.map((row) => row.map((on) => (on ? '1' : '0')).join(''))
  const columns = dark.map((_, x) => dark.map((row) => (row[x] ? '1' : '0')).join(''))
  for (const line of [...rows, ...columns]) {
    for (const run of line.match(/0{5,}|1{5,}/g) ?? []) score += run.length - 2
    for (let at = 0; at + 11 <= size; at++) {
      const part = line.slice(at, at + 11)
      if (part === '10111010000' || part === '00001011101') score += 40
    }
  }
  let count = 0
  for (let y = 0; y < size; y++) {
    for (let x = 0; x < size; x++) {
      if (dark[y][x]) count++
      if (x > 0 && y > 0 && dark[y][x] === dark[y - 1][x] && dark[y][x] === dark[y][x - 1] && dark[y][x] === dark[y - 1][x - 1]) score += 3
    }
  }
  return score + Math.floor(Math.abs((count * 100) / (size * size) - 50) / 5) * 10
}
