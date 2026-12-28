const test = require('node:test');
const assert = require('node:assert');
const { handler } = require('./server.js');

const get = (url) => {
  const res = { setHeader() {}, end(body) { this.body = JSON.parse(body); } };
  handler({ url }, res);
  return res;
};

test('lists orders', () => assert.deepStrictEqual(get('/orders').body, { orders: [] }));
test('answers its health check', () => assert.strictEqual(get('/healthz').statusCode, 200));
test('answers 404 for anything else', () => assert.strictEqual(get('/nope').statusCode, 404));
