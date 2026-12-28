const fs = require('node:fs');
const path = require('node:path');
const { parseArgs } = require('node:util');

// Stands in for a query against your database.
const orders = [
  { date: '2026-01-30', total: 40 },
  { date: '2026-01-31', total: 25 },
  { date: '2026-01-31', total: 17 },
];

const report = (date) => {
  const day = orders.filter((o) => o.date === date);
  return { date, orders: day.length, total: day.reduce((sum, o) => sum + o.total, 0) };
};

module.exports = { report };
if (require.main === module) {
  const yesterday = new Date(Date.now() - 86_400_000).toISOString().slice(0, 10);
  const { values } = parseArgs({
    options: { date: { type: 'string', default: yesterday }, out: { type: 'string', default: 'out' } },
  });
  fs.mkdirSync(values.out, { recursive: true });
  // One file per date, replaced and never appended to: a second run changes nothing.
  fs.writeFileSync(path.join(values.out, `${values.date}.json`), `${JSON.stringify(report(values.date))}\n`);
}
