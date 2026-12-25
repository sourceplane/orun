// Checks that the retired docs host sends each old address to its own page.
//
//   node website/check.mjs                              the redirect function
//   node website/check.mjs https://orun-docs.pages.dev  the live host, and
//                                                       that each page exists
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';

const source = await readFile(new URL('./functions/_middleware.js', import.meta.url), 'utf8');
const { onRequest } = await import(`data:text/javascript,${encodeURIComponent(source)}`);

const HOST = 'https://orun-docs.pages.dev';
const cases = {
  '/': '/docs/',
  '/cli/orun': '/docs/cli/orun/',
  '/cli/orun/': '/docs/cli/orun/',
  '/cli/orun-plan': '/docs/cli/orun-plan/',
  '/concepts/intent-model?ref=readme': '/docs/concepts/intent-model/?ref=readme',
  '/release-notes/v2.9.0': '/docs/release-notes/v2.9.0/',
  '/cockpit/overview': '/docs/cockpit/overview/',
  '/docs/cli/orun/': '/docs/cli/orun/',
  '/sitemap.xml': '/docs/sitemap.xml',
};

const live = process.argv[2];
const sleep = (ms) => new Promise((done) => setTimeout(done, ms));

async function answer(path) {
  if (!live) return onRequest({ request: new Request(HOST + path) });
  // A new deployment can take a little while to reach every location.
  let response;
  for (let tries = 0; tries < 12; tries++) {
    response = await fetch(live + path, { redirect: 'manual' });
    if (response.status === 301) break;
    await sleep(5000);
  }
  return response;
}

for (const [from, to] of Object.entries(cases)) {
  const response = await answer(from);
  assert.equal(response.status, 301, `${from} answered ${response.status}`);
  assert.equal(response.headers.get('location'), `https://orun.dev${to}`, from);
  if (live) {
    const page = await fetch(`https://orun.dev${to}`);
    assert.equal(page.status, 200, `https://orun.dev${to} answered ${page.status}`);
  }
  console.log(`${from} -> https://orun.dev${to}`);
}
