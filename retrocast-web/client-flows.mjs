// Optional offline browser regression. Run from retrocast-web with playwright-core
// (or PLAYWRIGHT_CORE_PATH) and its Chromium installed. No app server is used.
import assert from 'node:assert/strict';
import { mkdirSync, writeFileSync } from 'node:fs';
import { createRequire } from 'node:module';
import { join } from 'node:path';
import { build } from 'vite';

const { chromium } = createRequire(import.meta.url)(process.env.PLAYWRIGHT_CORE_PATH || 'playwright-core');
if (process.env.PROOF_DIR) mkdirSync(process.env.PROOF_DIR, { recursive: true });
const origin = 'https://fixture.invalid';
const people = [
  { id: '101', username: 'lark', display_name: 'Lark Finch' },
  { id: '102', username: 'wren', display_name: 'Wren Meadow' },
];
const members = people.map(user => ({
  user, user_id: user.id, guild_id: '10', roles: [], joined_at: '2024-04-12T12:00:00Z',
}));
const channels = ['general', 'studio'].map((name, position) => ({
  id: String(20 + position), guild_id: '10', type: 0, name, position,
}));
const dm = { id: '30', type: 1, recipients: people };

// Bundle the actual layout, controls, REST client and conversation stores.
// The UI reads only a fictional current user. There is no session or socket.
const fixture = {
  '/src/main.tsx': `
    import {createRoot} from 'react-dom/client';
    import {MemoryRouter, Routes, Route} from 'react-router';
    import './index.css';
    import AppLayout from './layouts/AppLayout';
    import ChatArea from './components/ChatArea';
    import {useGuildsStore} from './stores/guilds';
    import {useDMsStore} from './stores/dms';
    import {selectGuildChannels} from './lib/invite';
    async function start() {
      await useGuildsStore.getState().fetchGuilds();
      await selectGuildChannels('10');
      await useDMsStore.getState().fetchDMs();
      createRoot(document.getElementById('root')).render(
        <MemoryRouter><Routes><Route path="/" element={<AppLayout/>}>
          <Route index element={<ChatArea/>}/>
        </Route></Routes></MemoryRouter>
      );
    }
    void start();`,
  '/src/stores/auth.ts': `
    const view = {user: ${JSON.stringify(people)}[location.search === '?mobile' ? 1 : 0], isAuthenticated: true};
    export const useAuthStore = select => select(view);`,
  '/src/lib/gateway.ts': 'export const gateway = {};',
  '/src/lib/gateway-dispatcher.ts': 'export function initGatewayDispatcher() {}',
};
const bundle = await build({
  envFile: false, logLevel: 'error', build: { write: false },
  plugins: [{
    name: 'chat-fixture', enforce: 'pre',
    load(id) {
      const path = id.replaceAll('\\', '/');
      return Object.entries(fixture).find(([suffix]) => path.endsWith(suffix))?.[1];
    },
  }],
});
const assets = new Map(bundle.output.map(file => ['/' + file.fileName, file]));
const markdown = bundle.output.find(file => file.type === 'chunk' && file.isDynamicEntry
  && file.facadeModuleId?.endsWith('MarkdownContent.tsx'));
assert.ok(markdown, 'Formatting should load on demand');
const dialogs = new Map();
for (const name of ['GuildSettingsModal','ChannelModal','InviteModal','UserSettingsModal']) {
  const chunk = bundle.output.find(file => file.type === 'chunk' && file.isDynamicEntry
    && file.facadeModuleId?.endsWith('/' + name + '.tsx'));
  assert.ok(chunk, name + ' should load on demand');
  dialogs.set('/' + chunk.fileName,name);
}
const settingsPath = [...dialogs.keys()].find(path => dialogs.get(path) === 'GuildSettingsModal');
const browser = await chromium.launch({args:['--disable-background-networking', '--renderer-process-limit=2']});
const errors = [];
const conversation = [];
const button = (page, name) => page.getByRole('button', {name, exact: typeof name === 'string'});
const doubleClick = locator => locator.evaluate(el => { el.click(); el.click(); });
const draft = '  Our fictional\nsketch  ';

// Measure completed JS and CSS responses in the current navigation. Intercepted
// fixture responses are uncompressed. Check each size against the served bytes.
async function loadedAssets(page, stage) {
  const resources = await page.evaluate(() => performance.getEntriesByType('resource')
    .filter(entry => /\.(js|css)$/.test(entry.name))
    .map(entry => ({path:new URL(entry.name).pathname, bytes:entry.decodedBodySize})));
  let bytes = 0;
  for (const resource of resources) {
    const asset = assets.get(resource.path);
    assert.equal(resource.bytes, Buffer.byteLength(asset.code ?? asset.source));
    bytes += resource.bytes;
  }
  assert.ok(resources.some(r => r.path.endsWith('.js')));
  assert.ok(resources.some(r => r.path.endsWith('.css')));
  console.log(stage, JSON.stringify({bytes, resources}));
}

async function proof(page, name) {
  assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth));
  if (process.env.PROOF_DIR) {
    const image = await page.screenshot({animations:'disabled'});
    writeFileSync(join(process.env.PROOF_DIR, name + '.png'), image, {flag:'wx'});
  }
}

async function client(mobile) {
  const context = await browser.newContext({
    serviceWorkers: 'block', isMobile: mobile, hasTouch: mobile,
    viewport: mobile ? {width:390,height:844} : {width:1280,height:800},
  });
  context.setDefaultTimeout(5000);
  const me = people[Number(mobile)];
  const peer = people[Number(!mobile)];
  const calls = {recipients:[], sends:[], history:[], formatting:0, dialogs:[], denyHistory:false, holdSend:null, holdHistory:null};
  await context.route('**/*', async route => {
    const req = route.request();
    const url = new URL(req.url());
    const path = url.pathname;
    const key = req.method() + ' ' + path;
    const data = value => route.fulfill({json:{data:value}});
    const fail = status => route.fulfill({status,json:{error:{
      code:status === 403 ? 'MISSING_PERMISSIONS' : 'UNAVAILABLE', message:'Synthetic error',
    }}});
    if (url.origin === origin) {
      const asset = assets.get(path === '/' ? '/index.html' : path);
      if (dialogs.has(path)) {
        calls.dialogs.push(dialogs.get(path));
        if (path === settingsPath) {
          if (calls.failSettings) return fail(503);
          if (calls.holdSettings) await calls.holdSettings;
        }
      }
      if (asset === markdown) calls.formatting++;
      if (asset) return route.fulfill({
        contentType:path === '/' ? 'text/html' : path.endsWith('.css') ? 'text/css' : 'text/javascript',
        body:Buffer.from(asset.code ?? asset.source),
      });
      if (path === '/vite.svg') return route.fulfill({status:204});
      if (key === 'GET /api/v1/users/@me/guilds') return data([{id:'10',name:'Sketch Club',owner_id:'150'}]);
      if (key === 'GET /api/v1/guilds/10/channels') return data(channels);
      if (key === 'GET /api/v1/guilds/10/invites') return data([]);
      if (key === 'GET /api/v1/guilds/10/roles') return data([]);
      if (key === 'GET /api/v1/guilds/10/members/' + me.id) return data(members.find(m=>m.user_id === me.id));
      if (key === 'GET /api/v1/guilds/10/members') return data(members);
      if (key === 'GET /api/v1/users/@me/channels') return data([]);
      if (key === 'POST /api/v1/users/@me/channels') {
        calls.recipients.push(req.postDataJSON());
        if (!mobile && calls.recipients.length === 1) return fail(503);
        return data(dm);
      }
      const hit = /^\/api\/v1\/channels\/(20|21|30)\/(messages|typing)$/.exec(path);
      if (hit) {
        const [,id,action] = hit;
        if (action === 'typing') return route.fulfill({status:204});
        if (req.method() === 'GET') {
          calls.history.push(id);
          if (id === '20' && calls.holdHistory) {
            await calls.holdHistory;
            return fail(403);
          }
          if (id === '20' && calls.denyHistory) return fail(403);
          return data(id === dm.id ? conversation : []);
        }
        if (req.method() === 'POST') {
          const body = req.postDataJSON();
          calls.sends.push({id,body});
          if (calls.holdSend) {
            await calls.holdSend;
            return fail(403);
          }
          const message = {
            id:String(500 + calls.sends.length), channel_id:id, author_id:me.id, author_username:me.username,
            author_display_name:me.display_name, created_at:'2025-01-10T11:00:00Z', ...body,
          };
          if (id === dm.id) conversation.push(message);
          return data(message);
        }
      }
    }
    errors.push('Unexpected request ' + key);
    return route.abort();
  });
  const page = await context.newPage();
  page.on('pageerror', error => { errors.push(error.message); console.error(error.message); });
  page.on('websocket', () => errors.push('Unexpected socket'));
  await page.goto(origin + (mobile ? '/?mobile' : '/'));
  await page.getByPlaceholder('Message #general').waitFor();
  return {page, calls, peer};
}

try {
  console.log('Chromium',browser.version(), 'desktop 1280x800 and mobile 390x844');
  const desktop = await client(false);
  const mobile = await client(true);
  const {page, calls, peer} = desktop;
  const dmInput = page.getByPlaceholder('Message this channel');
  await page.locator('main').getByRole('button',{name:/Lark Finch/}).click();
  await page.getByText('Member Since').waitFor();
  assert.equal(await button(page,'Message').count(),0);
  await page.keyboard.press('Escape');
  await button(page, /Wren Meadow/).click();
  await proof(page, 'desktop-profile');
  await doubleClick(button(page, 'Message'));
  await page.getByText(/Couldn.t open the conversation/).waitFor();
  assert.equal(calls.recipients.length,1);
  assert.ok(await page.getByPlaceholder('Message #general').isVisible());
  await button(page, 'Message').click();
  await dmInput.waitFor();
  await page.locator('main').getByText(peer.display_name,{exact:true}).waitFor();
  assert.deepEqual(calls.recipients,Array(2).fill({recipient_id:peer.id}));
  await dmInput.fill('Meet at the sketchbook.');
  await doubleClick(button(page, 'Send'));
  await page.waitForFunction(() => document.querySelector('textarea').value === '');
  assert.deepEqual(calls.sends,[{id:dm.id,body:{content:'Meet at the sketchbook.',attachment_ids:[]}}]);
  console.log('PASS desktop profile, repeated clicks, failure, retry, DM navigation and one send');

  const phone = mobile.page;
  const menu = phone.getByLabel('Toggle sidebar');
  await menu.tap();
  await phone.getByTitle('Direct Messages').tap();
  await phone.getByText(/No conversations yet/).waitFor();
  await button(phone,'New message').tap();
  const find = phone.getByLabel('Find a member');
  await button(phone, /@lark/).waitFor();
  assert.equal(await button(phone, /@wren/).count(),0);
  await find.fill('lark');
  const pick = button(phone, /@lark/);
  await pick.waitFor();
  await proof(phone,'mobile-picker');
  await pick.tap();
  await phone.getByText('Meet at the sketchbook.').waitFor();
  assert.equal(await menu.getAttribute('aria-expanded'),'false');
  assert.deepEqual(mobile.calls.recipients,[{recipient_id:mobile.peer.id}]);
  assert.equal(mobile.calls.history.at(-1),dm.id);
  await loadedAssets(phone,'plain');
  await proof(phone,'mobile-conversation');
  await menu.tap();
  await button(phone,'New message').tap();
  await button(phone,'Cancel').tap();
  assert.equal(await menu.getAttribute('aria-expanded'),'true');
  await button(phone,'New message').tap();
  await button(phone, /@lark/).tap();
  assert.equal(await menu.getAttribute('aria-expanded'),'false');
  assert.equal(mobile.calls.recipients.length,1);
  console.log('PASS mobile empty inbox, shared member search, recipient, drawer and synthetic history');

  mobile.calls.denyHistory = true;
  await menu.tap();
  await phone.getByTitle('Sketch Club').tap();
  const editor = phone.getByPlaceholder('Message #general');
  await phone.getByText(/permission to read/).waitFor();
  await editor.fill(draft);
  const hold = Promise.withResolvers();
  mobile.calls.holdSend = hold.promise;
  const sending = phone.waitForRequest(req => req.url().endsWith('/20/messages') && req.method() === 'POST');
  await button(phone,'Send').tap();
  await sending;
  await button(phone,'Sending…').waitFor();
  await menu.tap();
  await button(phone,'studio').tap();
  const studio = phone.getByPlaceholder('Message #studio');
  assert.equal(await studio.inputValue(),'');
  await studio.fill('A separate sketch');
  const refused = phone.waitForResponse(response => response.status() === 403 && response.request().method() === 'POST');
  hold.resolve();
  await refused;
  mobile.calls.holdSend = null;
  await phone.getByText(/No messages yet/).waitFor();
  assert.deepEqual(await phone.getByRole('alert').allTextContents(),[]);
  assert.equal(await studio.inputValue(),'A separate sketch');
  await menu.tap();
  await button(phone,'general').tap();
  await phone.getByText(/permission to read/).waitFor();
  await phone.getByText(/permission to send/).waitFor();
  assert.equal(await editor.inputValue(),draft);
  assert.ok(await editor.isEnabled());
  assert.equal(await button(phone,'Sending…').count(),0);
  assert.equal(mobile.calls.sends.length,1);
  await proof(phone,'mobile-permissions');
  mobile.calls.denyHistory = false;
  await button(phone,'Retry history').tap();
  await phone.getByText(/No messages yet/).waitFor();
  assert.equal(await editor.inputValue(),draft);
  await button(phone,'Retry').tap();
  await phone.waitForFunction(() => document.querySelector('textarea').value === '');
  assert.deepEqual(mobile.calls.sends,Array(2).fill({id:'20',body:{content:draft.trim(),attachment_ids:[]}}));
  assert.deepEqual(await phone.getByRole('alert').allTextContents(),[]);
  await menu.tap();
  await button(phone,'studio').tap();
  assert.equal(await studio.inputValue(),'A separate sketch');
  console.log('PASS deferred 403 across channel switch, draft isolation, read/send notices, explicit retries');
  const late = Promise.withResolvers();
  mobile.calls.holdHistory = late.promise;
  const started = phone.waitForRequest(req => req.url().endsWith('/20/messages') && req.method() === 'GET');
  await menu.tap();
  await button(phone,'general').tap();
  await started;
  await menu.tap();
  await button(phone,'studio').tap();
  const lateDenial = phone.waitForResponse(res => res.url().endsWith('/20/messages') && res.status() === 403);
  late.resolve();
  await lateDenial;
  mobile.calls.holdHistory = null;
  await phone.getByText(/No messages yet/).waitFor();
  assert.equal(await studio.inputValue(),'A separate sketch');
  assert.deepEqual(await phone.getByRole('alert').allTextContents(),[]);
  await phone.getByTitle('Show member list').tap();
  await phone.locator('main').getByRole('button',{name:/Lark Finch/}).tap();
  await button(phone,'Message').waitFor();
  await proof(phone,'mobile-profile');
  await button(phone,'Message').tap();
  await phone.getByText('Meet at the sketchbook.').waitFor();
  assert.equal(mobile.calls.recipients.length,1);
  await menu.tap();
  await phone.getByTitle('Sketch Club').tap();
  await phone.getByTitle('Show member list').waitFor();
  assert.equal(await editor.inputValue(),'');
  console.log('PASS late history refusal ignored, mobile profile reopens the same DM with no additional POST');
  assert.equal(mobile.calls.formatting,0);
  assert.equal(calls.formatting,0);
  await dmInput.fill('Please check **the second page**.');
  await button(page,'Send').click();
  await page.waitForFunction(() => document.querySelector('textarea').value === '');
  await dmInput.fill('Visit https://example.test/notes');
  await button(page,'Send').click();
  await page.waitForFunction(() => document.querySelector('textarea').value === '');
  // There is no live gateway in this fixture. Reopen the inbox to read the
  // two new messages via the same saved history as the first message.
  await phone.reload();
  await phone.getByPlaceholder('Message #general').waitFor();
  await menu.tap();
  await phone.getByTitle('Direct Messages').tap();
  await button(phone,'New message').tap();
  await pick.tap();
  await phone.locator('strong').filter({hasText:'the second page'}).waitFor();
  await phone.locator('a[href="https://example.test/notes"]').waitFor();
  await loadedAssets(phone,'formatted');
  assert.equal(mobile.calls.formatting,1);
  console.log('PASS plain text fetched no Markdown code. Bold and link messages shared one deferred load.');
  // Visit the server only after both plain and formatted DM history have rendered.
  assert.deepEqual(mobile.calls.dialogs,[]);
  assert.deepEqual(calls.dialogs,[]);
  await page.getByTitle('Sketch Club').click();
  const compose = page.getByPlaceholder('Message #general');
  await compose.fill(draft);
  const settings = page.getByTitle('Server Settings');
  const heading = name => page.getByRole('heading',{name,exact:true});
  const gate = Promise.withResolvers();
  calls.holdSettings = gate.promise;
  const startedSettings = page.waitForRequest(req => req.url().endsWith(settingsPath));
  await settings.click();
  await startedSettings;
  await page.getByText('Loading…',{exact:true}).waitFor();
  await button(page,'Close').click();
  const done = page.waitForResponse(r => r.url().endsWith(settingsPath));
  gate.resolve();
  await done;
  assert.equal(await heading('Server Settings').count(),0);
  assert.equal(await compose.inputValue(),draft);
  await settings.click();
  await heading('Server Settings').waitFor();
  await button(page,'Roles').click();
  await page.getByText('No roles yet').waitFor();
  await button(page,'Close').click();
  assert.deepEqual(calls.dialogs,['GuildSettingsModal']);
  await button(page,'Create Channel').click();
  await heading('Create Channel').waitFor();
  await button(page,'Cancel').click();
  await button(page,'general').hover();
  await page.getByTitle('Edit channel').first().click();
  await heading('Edit Channel').waitFor();
  await button(page,'Cancel').click();
  await page.getByTitle('Invite People').click();
  await page.getByText(/No active invites/).waitFor();
  await button(page,'Done').click();
  await page.getByTitle('User Settings').click();
  await heading('User Settings').waitFor();
  await button(page,'Close').click();
  assert.equal(await compose.inputValue(),draft);
  assert.deepEqual(calls.dialogs,['GuildSettingsModal','ChannelModal','InviteModal','UserSettingsModal']);
  await loadedAssets(page,'all dialogs without formatting');
  console.log('PASS each dialog fetched on first use, one channel chunk for create/edit, draft survives dismissal');

  const phoneInput = phone.getByPlaceholder('Message this channel');
  await phoneInput.fill(draft);
  mobile.calls.failSettings = true;
  await menu.tap();
  await phone.getByTitle('Sketch Club').tap();
  await menu.tap();
  await phone.getByTitle('Server Settings').tap();
  await phone.getByText(/load this dialog/).waitFor();
  await button(phone,'Close').tap();
  await phone.getByTitle('Direct Messages').tap();
  await button(phone,/Lark Finch/).tap();
  assert.equal(await phoneInput.inputValue(),draft);
  console.log('PASS failed settings chunk stays local, chat and DM draft remain usable');
  assert.deepEqual(errors,[]);
  console.log('PASS two isolated Chromium contexts, no unexpected requests, sockets or page errors');
} finally {
  await browser.close();
}
