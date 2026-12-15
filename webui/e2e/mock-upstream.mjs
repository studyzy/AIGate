// 最小 OpenAI 兼容上游：模型列表 + 固定 chat completion，供 e2e 跑通拉取、转发与用量记账。
import http from "node:http";

const port = Number(process.env.MOCK_UPSTREAM_PORT ?? 19090);

const server = http.createServer((req, res) => {
  let body = "";
  req.on("data", (chunk) => (body += chunk));
  req.on("end", () => {
    if (req.method === "GET" && req.url === "/v1/models") {
      res.writeHead(200, { "Content-Type": "application/json" });
      res.end(
        JSON.stringify({
          data: [
            { id: "mock-model-e2e", object: "model" },
            { id: "mock-model-fallback", object: "model" },
            {
              id: "mock-model-rich",
              object: "model",
              name: "Rich Mock",
              context_window: 200000,
              max_output_tokens: 64000,
              input_modalities: ["text", "image"],
              effort: { supported_levels: ["low", "high"] },
            },
          ],
        }),
      );
      return;
    }
    if (req.method === "POST" && req.url === "/v1/chat/completions") {
      res.writeHead(200, { "Content-Type": "application/json" });
      res.end(
        JSON.stringify({
          id: "chatcmpl-mock",
          object: "chat.completion",
          created: Math.floor(Date.now() / 1000),
          model: "mock-model",
          choices: [{ index: 0, message: { role: "assistant", content: "hello" }, finish_reason: "stop" }],
          usage: { prompt_tokens: 7, completion_tokens: 3, total_tokens: 10 },
        }),
      );
      return;
    }
    res.writeHead(404, { "Content-Type": "application/json" });
    res.end(JSON.stringify({ error: { message: "not found" } }));
  });
});

server.listen(port, "127.0.0.1", () => {
  console.log("mock upstream listening on " + port);
});
