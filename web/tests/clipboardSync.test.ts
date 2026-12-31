import assert from 'node:assert/strict'
import test from 'node:test'
import { createClipboardSync } from '../src/lib/clipboardSync.ts'

function harness() {
  const writes: { text: string; resolve: () => void; reject: (error: Error) => void }[] = []
  const state = { notice: null as string | null, synced: 0 }
  const sync = createClipboardSync({
    write: text => new Promise<void>((resolve, reject) => { writes.push({ text, resolve, reject }) }),
    synced: () => { state.synced++ },
    failed: text => { state.notice = text },
    clear: () => { state.notice = null },
  })
  return { sync, writes, state }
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
