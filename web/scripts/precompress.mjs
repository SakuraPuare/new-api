/*
Copyright (C) 2023-2026 QuantumNous

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU Affero General Public License as
published by the Free Software Foundation, either version 3 of the
License, or (at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
GNU Affero General Public License for more details.

You should have received a copy of the GNU Affero General Public License
along with this program. If not, see <https://www.gnu.org/licenses/>.

For commercial licensing, please contact support@quantumnous.com
*/
/**
 * Write a `<file>.br` sibling for every compressible build artifact.
 *
 * The Go server serves these bytes verbatim when the client advertises
 * `Accept-Encoding: br`. It cannot compress on demand: brotli quality 11 over
 * the multi-megabyte entry chunk takes seconds of CPU, and Cloudflare's own
 * re-compression of an already gzipped body is barely better than gzip
 * (1.49 MB vs 1.53 MB for the entry chunk, where real brotli gets 0.83 MB).
 */
import { readdir, readFile, writeFile } from 'node:fs/promises'
import { join, extname, sep } from 'node:path'
import { createHash } from 'node:crypto'
import { brotliCompressSync, constants } from 'node:zlib'

const DIST = join(import.meta.dirname, '..', 'dist')
const COMPRESSIBLE = new Set([
  '.js',
  '.css',
  '.html',
  '.json',
  '.svg',
  '.txt',
  '.webmanifest',
])
// Below this size the brotli header outweighs the savings.
const MIN_BYTES = 1024
// Quality 11 is ~9x slower than 9 for a few percent, so only pay it on the
// initial-load chunks. rsbuild puts those in static/js and static/css, and the
// lazy route chunks under a static/js/async directory. Selecting on the path,
// not on the byte size, keeps them at q11 no matter how large they grow; the
// previous 2 MiB size ceiling silently demoted the entry chunk to q9 and cost
// 39 KB on the one asset every visitor downloads.
const LAZY_CHUNK_MARKER = `${sep}async${sep}`

async function* walk(dir) {
  for (const entry of await readdir(dir, { withFileTypes: true })) {
    const full = join(dir, entry.name)
    if (entry.isDirectory()) yield* walk(full)
    else if (entry.isFile()) yield full
  }
}

let written = 0
let rawBytes = 0
let compressedBytes = 0

for await (const file of walk(DIST)) {
  if (!COMPRESSIBLE.has(extname(file))) continue
  const raw = await readFile(file)
  if (raw.length < MIN_BYTES) continue
  const quality = file.includes(LAZY_CHUNK_MARKER) ? 9 : 11
  const compressed = brotliCompressSync(raw, {
    params: {
      [constants.BROTLI_PARAM_QUALITY]: quality,
      [constants.BROTLI_PARAM_SIZE_HINT]: raw.length,
    },
  })
  await writeFile(`${file}.br`, compressed)
  written += 1
  rawBytes += raw.length
  compressedBytes += compressed.length
}

console.log(
  `precompress: ${written} files, ${rawBytes} -> ${compressedBytes} bytes`
)

// The chunk names hash the *source*, not the compressed bytes, and the server
// marks /static/ immutable for a year. So changing a compression parameter
// rewrites every .br under an unchanged URL, and Cloudflare keeps serving the
// previous bytes for a year — the new build is unreachable. index.html is the
// one asset served no-cache, so it is where a build stamp can travel: append
// the compressed bytes' hash to each /static/ reference and the next deploy
// lands on fresh URLs. Cost is one extra cache entry per build; the old ones
// simply fall out of use.
const INDEX_HTML = join(DIST, 'index.html')
let html = await readFile(INDEX_HTML, 'utf8')
const stampOf = (body) =>
  createHash('sha256').update(body).digest('hex').slice(0, 8)

const refs = new Set(
  Array.from(html.matchAll(/"(\/static\/[^"]+)"/g), (match) => match[1])
)
let stamped = 0
for (const ref of refs) {
  let body
  try {
    body = await readFile(`${join(DIST, ref)}.br`)
  } catch {
    continue
  }
  html = html.split(`"${ref}"`).join(`"${ref}?v=${stampOf(body)}"`)
  stamped += 1
}
await writeFile(INDEX_HTML, html)

// index.html itself was compressed before the rewrite, so refresh its sibling.
const indexRaw = Buffer.from(html, 'utf8')
if (indexRaw.length >= MIN_BYTES) {
  await writeFile(
    `${INDEX_HTML}.br`,
    brotliCompressSync(indexRaw, {
      params: {
        [constants.BROTLI_PARAM_QUALITY]: 11,
        [constants.BROTLI_PARAM_SIZE_HINT]: indexRaw.length,
      },
    })
  )
}

console.log(`precompress: stamped ${stamped} index.html references`)
