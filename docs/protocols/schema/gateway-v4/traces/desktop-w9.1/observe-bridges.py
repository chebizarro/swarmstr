"""Optional browser capture; see README for the pinned upstream Clock server."""

import argparse
import asyncio
import json
from pathlib import Path

from clock import mcp as clock_server
from mcp.client import Client, advertise
from mcp.server.apps import APP_MIME_TYPE, EXTENSION_ID
from playwright.async_api import async_playwright


def write_trace(path, records):
    path.write_text("".join(json.dumps(record, separators=(",", ":")) + "\n" for record in records))


async def observe_mcp(page):
    async with Client(clock_server, extensions=[advertise(EXTENSION_ID, {"mimeTypes": [APP_MIME_TYPE]})]) as client:
        tool = next(tool for tool in (await client.list_tools()).tools if tool.name == "get_time")
        uri = tool.meta["ui"]["resourceUri"]
        ui = (await client.read_resource(uri)).contents[0]
        assert ui.mime_type == APP_MIME_TYPE
        result = await client.call_tool("get_time", {})
        await page.set_content("<body></body>")
        await page.evaluate(r"""([html, result]) => {
          const frame = document.createElement('iframe');
          frame.setAttribute('sandbox', 'allow-scripts');
          window.capture = [];
          const send = message => {
            window.capture.push({direction: 'host-to-view', message});
            frame.contentWindow.postMessage(message, '*');
          };
          window.addEventListener('message', event => {
            if (event.source !== frame.contentWindow || event.data?.jsonrpc !== '2.0') return;
            const message = event.data;
            window.capture.push({direction: 'view-to-host', message});
            if (message.method === 'ui/initialize') {
              send({jsonrpc: '2.0', id: message.id, result: {
                protocolVersion: '2026-01-26', hostInfo: {name: 'Metiq test host', version: '1.0.0'},
                hostCapabilities: {}, hostContext: {}
              }});
            } else if (message.method === 'ui/notifications/initialized') {
              send({jsonrpc: '2.0', method: 'ui/notifications/tool-input', params: {arguments: {}}});
              send({jsonrpc: '2.0', method: 'ui/notifications/tool-result', params: result});
            }
          });
          frame.srcdoc = `<meta http-equiv="Content-Security-Policy" content="default-src 'none'; script-src 'unsafe-inline'">` + html;
          document.body.append(frame);
        }""", [ui.text, result.model_dump(by_alias=True, exclude_none=True)])
        await page.frame_locator("iframe").get_by_text(result.content[0].text, exact=True).wait_for(timeout=5000)
        seen = await page.evaluate("window.capture")
        assert [row["message"].get("method") for row in seen] == [
            "ui/initialize", None, "ui/notifications/initialized", "ui/notifications/tool-input", "ui/notifications/tool-result"
        ]
        return seen


async def observe_board(page, repo, traces):
    source = (repo / "internal/webui/src/js/surfaces.js").read_text()
    bridge = source[source.index("  function boardBridgeDispatch("):source.index("  function installBoardBridge(")]
    steps = [json.loads(line) for line in (traces / "board-handlers.jsonl").read_text().splitlines()]
    replies = {row["id"]: row["payload"] for row in steps if row["op"] == "reply"}
    rpc = {row["method"]: [row["params"], replies[row["id"]]] for row in steps if row["op"] == "expect"}
    await page.set_content("<body></body>")
    await page.evaluate(r"""([bridge, rpc]) => {
      const frame = document.createElement('iframe');
      frame.setAttribute('sandbox', 'allow-scripts');
      const boardWidgetFrames = [{frame, ticket: 'fixture-ticket'}];
      const callMethod = (method, params) => {
        const [want, reply] = rpc[method];
        if (Object.keys(params).length !== Object.keys(want).length ||
            Object.keys(want).some(key => JSON.stringify(want[key]) !== JSON.stringify(params[key]))) {
          throw new Error('board RPC parameter drift for ' + method);
        }
        return Promise.resolve(reply);
      };
      window.capture = [];
      let complete;
      window.boardComplete = new Promise(resolve => { complete = resolve; });
      const dispatchWidgetMessage = eval(bridge + '\n onBoardWidgetMessage');
      window.addEventListener('message', event => {
        if (event.source !== frame.contentWindow) return;
        if (event.data?.source === 'metiq-board-widget') {
          window.capture.push({direction: 'view-to-host', message: event.data});
          dispatchWidgetMessage(event);
        } else if (event.data?.fixtureObservedReply) {
          window.capture.push({direction: 'host-to-view', message: event.data.fixtureObservedReply});
          if (event.data.fixtureObservedReply.id === '3') complete(window.capture);
        }
      });
      frame.srcdoc = `<meta http-equiv="Content-Security-Policy" content="default-src 'none'; script-src 'unsafe-inline'">
        <output id="status">working</output><script>
        const requests = [ ['prompt.authorize', {}], ['data.read', {bindingId:'dash.stats',params:{range:'7d'}}],
          ['action', {action:'dash.refresh'}], ['event', {payload:{clicked:true}}] ];
        let index = 0;
        const request = () => {
          const [method, params] = requests[index];
          parent.postMessage({source:'metiq-board-widget',type:'request',id:String(index),method,params},'*');
        };
        addEventListener('message', event => {
          const reply = event.data;
          if (event.source !== parent || reply.source !== 'metiq-board-host' || reply.id !== String(index)) return;
          parent.postMessage({fixtureObservedReply:reply}, '*');
          if (!reply.ok) { document.querySelector('#status').textContent = 'failed'; return; }
          if (++index < requests.length) request();
          else document.querySelector('#status').textContent = 'finished';
        });
        request();
        </script>`;
      document.body.append(frame);
    }""", [bridge, rpc])
    await page.frame_locator("iframe").get_by_text("finished", exact=True).wait_for(timeout=5000)
    # The child's final postMessage and DOM update are distinct browser events.
    observed = await asyncio.wait_for(page.evaluate("window.boardComplete"), timeout=5)
    assert len(observed) == 8
    return observed


async def main(args):
    async with async_playwright() as playwright:
        browser = await playwright.chromium.launch(executable_path=args.chromium, headless=True, args=[
            "--use-mock-keychain", "--password-store=basic", "--disable-background-networking"
        ])
        try:
            for name, observe in [("mcp-bridge", observe_mcp), ("board-bridge", lambda page: observe_board(page, args.repo, args.traces))]:
                page = await browser.new_page()
                await page.route("**/*", lambda route: route.abort())
                write_trace(args.traces / f"{name}.jsonl", await observe(page))
                await page.close()
        finally:
            await browser.close()


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("repo", type=Path)
    parser.add_argument("traces", type=Path)
    parser.add_argument("--chromium")
    asyncio.run(main(parser.parse_args()))
