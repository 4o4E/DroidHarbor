import assert from 'node:assert/strict'
import test from 'node:test'
import { createClipboardSync, type ClipboardCompletion } from '../src/lib/clipboardSync.ts'

function harness() {
  const writes: { text: string; resolve: () => void; reject: (error: Error) => void }[] = []
  const state = { notice: null as string | null, synced: 0 }
  const completions: ClipboardCompletion[] = []
  let retry: (() => Promise<void>) | undefined
  let sequence = 0
  const controller = createClipboardSync({
    write: text => new Promise<void>((resolve, reject) => { writes.push({ text, resolve, reject }) }),
    synced: copy => { state.synced++; completions.push(copy) },
    failed: (_error, action) => { state.notice = writes.at(-1)!.text; retry = action },
    clear: () => { state.notice = null },
  })
  const sync = { ...controller, push: (text: string) => controller.push({ text, copySource: 'phone', copySequence: ++sequence }) }
  return { sync, writes, state, completions, retry: () => retry!() }
}

test('writes multiline Unicode text unchanged and never clears the computer clipboard', async () => {
  const { sync, writes, state } = harness()
  const text = '第一行\r\n\t第二行 👩‍💻\n' + '长'.repeat(80_000)
  await sync.push('')
  const pushed = sync.push(text)
  assert.deepEqual(writes.map(write => write.text), [text])
  writes[0].resolve()
  await pushed
  assert.deepEqual(state, { notice: null, synced: 1 })
})

test('a denied write stays visible until a newer copy succeeds', async () => {
  const { sync, writes, state } = harness()
  const first = sync.push('一')
  writes[0].reject(new Error('denied'))
  await first
  assert.deepEqual(state, { notice: '一', synced: 0 })
  const second = sync.push('二')
  writes[1].resolve()
  await second
  assert.deepEqual(state, { notice: null, synced: 1 })
})

test('a late failure of a superseded copy does not offer stale text', async () => {
  const { sync, writes, state } = harness()
  const first = sync.push('旧')
  const second = sync.push('新')
  writes[1].resolve()
  await second
  writes[0].reject(new Error('denied'))
  await first
  assert.deepEqual(state, { notice: null, synced: 1 })
})

test('turning sync off drops the notice and ignores the write in flight', async () => {
  const { sync, writes, state } = harness()
  const failed = sync.push('一')
  writes[0].reject(new Error('denied'))
  await failed
  const inFlight = sync.push('二')
  sync.cancel()
  assert.equal(state.notice, null)
  writes[1].reject(new Error('denied'))
  await inFlight
  assert.deepEqual(state, { notice: null, synced: 0 })
})


test('completion before the RTC event prevents a duplicate write and failure', async () => {
  const { sync, writes, state } = harness()
  sync.complete({ copySource: 'phone', copySequence: 1 })
  await sync.push('already copied elsewhere')
  assert.equal(writes.length, 0)
  assert.equal(state.notice, null)
})

test('an older or other-device completion leaves the newest failure visible', async () => {
  const { sync, writes, state } = harness()
  const first = sync.push('old')
  writes[0].reject(new Error('denied'))
  await first
  const second = sync.push('new')
  writes[1].reject(new Error('denied'))
  await second
  sync.complete({ copySource: 'phone', copySequence: 1 })
  sync.complete({ copySource: 'another phone', copySequence: 99 })
  assert.equal(state.notice, 'new')
  sync.complete({ copySource: 'phone', copySequence: 2 })
  assert.equal(state.notice, null)
})

test('manual retry broadcasts the same event completion and clears the other window', async () => {
  const first = harness()
  const second = harness()
  const a = first.sync.push('same copy')
  const b = second.sync.push('same copy')
  first.writes[0].reject(new Error('denied'))
  second.writes[0].reject(new Error('denied'))
  await Promise.all([a, b])
  const retry = first.retry()
  first.writes[1].resolve()
  await retry
  assert.equal(first.state.synced, 1)
  assert.deepEqual(first.completions, [{ copySource: 'phone', copySequence: 1 }])
  second.sync.complete(first.completions[0])
  assert.equal(first.state.notice, null)
  assert.equal(second.state.notice, null)
})

test('a stale retry action cannot copy text after a newer event or cancellation', async () => {
  const { sync, writes, retry } = harness()
  const first = sync.push('old')
  writes[0].reject(new Error('denied'))
  await first
  const second = sync.push('new')
  await retry()
  assert.equal(writes.length, 2)
  sync.cancel()
  writes[1].reject(new Error('denied'))
  await second
  await retry()
  assert.equal(writes.length, 2)
})

test('a failed manual retry keeps the notice available', async () => {
  const { sync, writes, state, retry } = harness()
  const first = sync.push('copy')
  writes[0].reject(new Error('denied'))
  await first
  const manual = retry()
  writes[1].reject(new Error('denied again'))
  await manual
  assert.equal(state.notice, 'copy')
  assert.equal(state.synced, 0)
})
