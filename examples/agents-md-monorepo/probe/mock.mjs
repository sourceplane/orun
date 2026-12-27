// A stand-in for the model APIs that Claude Code, Codex, Gemini CLI and
// OpenCode call. It never thinks: it answers the first request with "read
// packages/api/src/routes.ts" and the next one with "done", and records which
// AGENTS.md markers each request carried. No model runs and nothing leaves
// 127.0.0.1.
import http from "node:http";
import { appendFileSync } from "node:fs";

const { FILE, LOG } = process.env;
let n = 0;

const markers = (body) => [...new Set(body.match(/(ROOT|API|WEB)_MARKER/g) ?? [])].join(" + ") || "none";

function stream(res, events) {
  res.writeHead(200, { "content-type": "text/event-stream" });
  for (const [event, data] of events) {
    res.write(`${event ? `event: ${event}\n` : ""}data: ${JSON.stringify(data)}\n\n`);
  }
  res.end();
}

http
  .createServer((req, res) => {
    let body = "";
    req.on("data", (chunk) => (body += chunk));
    req.on("end", () => {
      const url = req.url ?? "";
      const json = (value) => {
        res.writeHead(200, { "content-type": "application/json" });
        res.end(JSON.stringify(value));
      };
      if (req.method !== "POST" || !/messages|responses|enerateContent/.test(url) || /count/i.test(url)) {
        return json(/count/i.test(url) ? { input_tokens: 1, totalTokens: 1 } : { data: [], models: [] });
      }
      const request = JSON.parse(body);
      const tools = (request.tools ?? [])
        .flatMap((t) => (t.functionDeclarations ? t.functionDeclarations.map((f) => f.name) : [t.name]))
        .filter(Boolean);
      const hasRead = /tool_result|function_call_output|functionResponse/.test(body);
      // A request with no tools is housekeeping (a session title), not the agent's turn.
      if (tools.length) appendFileSync(LOG, `  ${hasRead ? "after reading the file" : "at launch"}: ${markers(body)}\n`);
      const tool = hasRead ? undefined : ["Read", "read", "read_file", "exec_command", "shell_command"].find((t) => tools.includes(t));
      const id = `call_${++n}`;

      if (url.includes("messages")) {
        const input = tool === "read" ? { filePath: FILE } : { file_path: FILE };
        return stream(res, [
          ["message_start", { type: "message_start", message: { id: `msg_${n}`, type: "message", role: "assistant", model: request.model, content: [], stop_reason: null, usage: { input_tokens: 1, output_tokens: 1 } } }],
          ["content_block_start", { type: "content_block_start", index: 0, content_block: tool ? { type: "tool_use", id: `toolu_${n}`, name: tool, input: {} } : { type: "text", text: "" } }],
          ["content_block_delta", { type: "content_block_delta", index: 0, delta: tool ? { type: "input_json_delta", partial_json: JSON.stringify(input) } : { type: "text_delta", text: "done" } }],
          ["content_block_stop", { type: "content_block_stop", index: 0 }],
          ["message_delta", { type: "message_delta", delta: { stop_reason: tool ? "tool_use" : "end_turn" }, usage: { output_tokens: 1 } }],
          ["message_stop", { type: "message_stop" }],
        ]);
      }
      if (url.includes("responses")) {
        const args = tool === "exec_command" ? { cmd: `cat ${FILE}` } : { command: `cat ${FILE}` };
        const item = tool
          ? { type: "function_call", id: `fc_${n}`, call_id: id, name: tool, arguments: JSON.stringify(args) }
          : { type: "message", id: `msg_${n}`, role: "assistant", content: [{ type: "output_text", text: "done" }] };
        return stream(res, [
          ["response.created", { type: "response.created", response: { id: `resp_${n}` } }],
          ["response.output_item.done", { type: "response.output_item.done", output_index: 0, item }],
          ["response.completed", { type: "response.completed", response: { id: `resp_${n}`, usage: { input_tokens: 1, output_tokens: 1, total_tokens: 2 } } }],
        ]);
      }
      const part = tool ? { functionCall: { name: tool, args: { file_path: FILE } } } : { text: "done" };
      const answer = {
        candidates: [{ index: 0, content: { role: "model", parts: [part] }, finishReason: "STOP" }],
        usageMetadata: { promptTokenCount: 1, candidatesTokenCount: 1, totalTokenCount: 2 },
      };
      return url.includes("stream") ? stream(res, [[null, answer]]) : json(answer);
    });
  })
  .listen(9999, "127.0.0.1");
