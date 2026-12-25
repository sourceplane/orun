// Checks that the retired docs host permanently (301) sends each old address
// to its own page.
//
//   node website/check.mjs                              the redirect function
//   node website/check.mjs https://orun-docs.pages.dev  the live host, and
//                                                       that each page exists
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';

const read = (name) => readFile(new URL(name, import.meta.url), 'utf8');
const { onRequest } = await import(`data:text/javascript,${encodeURIComponent(await read('./functions/_middleware.js'))}`);

const HOST = 'https://orun-docs.pages.dev';
const cases = {
  '/cli/orun/': '/docs/cli/orun/',
  '/concepts/intent-model?ref=readme': '/docs/concepts/intent-model/?ref=readme',
  '/docs/cli/orun/': '/docs/cli/orun/',
  '/sitemap.xml': '/docs/sitemap.xml',
  // Section folders, which have no page of their own on either site.
  '/ai-context/': '/docs/ai-context/orun-repositories/',
  '/architecture/': '/docs/architecture/internals/',
  '/cli': '/docs/cli/orun/',
  '/cli/': '/docs/cli/orun/',
  '/cockpit/': '/docs/cli/orun-tui/',
  '/compositions/': '/docs/concepts/compositions/',
  '/concepts/': '/docs/concepts/intent-model/',
  '/examples/': '/docs/examples/review-pull-request/',
  '/execute/': '/docs/execute/runners/',
  '/overview/': '/docs/overview/what-is-orun/',
  '/reference/': '/docs/reference/configuration/',
  '/start/': '/docs/start/installation/',
};
// Every page the old site had when it was retired, at the same path under /docs.
for (const page of (await read('./old-pages.txt')).trim().split('\n')) {
  cases[page] = page === '/' ? '/docs/' : `/docs${page}/`;
}

const live = process.argv[2];
const sleep = (ms) => new Promise((done) => setTimeout(done, ms));

async function answer(path, target) {
  if (!live) return onRequest({ request: new Request(HOST + path) });
  // A new deployment can take a little while to reach every location.
  let response;
  for (let tries = 0; tries < 12; tries++) {
    response = await fetch(live + path, { redirect: 'manual' });
    if (response.status === 301 && response.headers.get('location') === target) break;
    await sleep(5000);
  }
  return response;
}

const failures = [];
async function check([from, to]) {
  const target = `https://orun.dev${to}`;
  try {
    const response = await answer(from, target);
    assert.equal(response.status, 301, `${from} answered ${response.status}`);
    assert.equal(response.headers.get('location'), target, `${from} went to ${response.headers.get('location')}`);
    let page = '';
    if (live) {
      const landed = await fetch(target);
      assert.equal(landed.status, 200, `${target} answered ${landed.status}`);
      page = ` (${landed.status}${landed.redirected ? ` at ${landed.url}` : ''})`;
    }
    console.log(`${response.status} ${from} -> ${target}${page}`);
  } catch (error) {
    failures.push(error.message);
  }
}

const queue = Object.entries(cases);
await Promise.all(Array.from({ length: 6 }, async () => {
  while (queue.length) await check(queue.shift());
}));
for (const failure of failures) console.error(failure);
console.log(`${Object.keys(cases).length - failures.length} of ${Object.keys(cases).length} old addresses pass`);
if (failures.length) process.exit(1);
