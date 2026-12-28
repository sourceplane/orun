const test = require('node:test');
const assert = require('node:assert');
const { report } = require('./job.js');

test('adds up one day', () => {
  assert.deepStrictEqual(report('2026-01-31'), { date: '2026-01-31', orders: 2, total: 42 });
});
test('reports a day without orders', () => {
  assert.deepStrictEqual(report('2026-02-01'), { date: '2026-02-01', orders: 0, total: 0 });
});
