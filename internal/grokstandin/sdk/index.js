// A stand-in for @cursor/sdk: the documented API that runner/groksession.ts uses, over a plain
// JSON of its own on the routes the real one calls (../standin.go). Nothing of the real SDK's
// protocol is in here.
import http from "node:http";

const backend = () => process.env.CURSOR_BACKEND_URL;

function post(path, body, token) {
  return new Promise((resolve, reject) => {
    const req = http.request(backend() + path, { method: "POST", agent: false, headers: { "content-type": "application/json", authorization: `Bearer ${token}` } }, resolve);
    req.on("error", reject);
    req.end(JSON.stringify(body));
  });
}

async function read(res) {
  let text = "";
  for await (const c of res) text += c;
  return text;
}

export class JsonlLocalAgentStore {
  constructor(dir) {
    this.dir = dir;
  }
}

export const Cursor = { configure() {} };

class Run {
  constructor(text, options, agent) {
    this.status = "running";
    this.done = this.go(text, options, agent);
  }

  async go(text, { model, onDelta, local }, agent) {
    const signedIn = JSON.parse(await read(await post("/auth/exchange_user_api_key", {}, agent.options.apiKey)));
    const tools = agent.options.tools.includes("mcp") ? (local?.customTools ?? {}) : {};
    const res = await post("/agent.v1.AgentService/RunSSE", { text, model, tools: Object.keys(tools) }, signedIn.accessToken);
    this.res = res;
    if (res.statusCode !== 200) {
      const e = JSON.parse((await read(res)).replace(/^[^{].*$/s, "{}"));
      return { status: "error", error: { message: e.message ?? `HTTP ${res.statusCode}`, code: e.code ?? { 401: "unauthenticated", 403: "permission_denied", 503: "unavailable" }[res.statusCode] } };
    }
    let rest = "";
    try {
      for await (const c of res) {
        const lines = (rest + c).split("\n\n");
        rest = lines.pop();
        for (const line of lines) {
          const e = JSON.parse(line.slice("data: ".length));
          if (e.type === "end") return { status: "finished", usage: e.usage };
          if (e.type !== "call") await onDelta?.({ update: e });
          else
            void tools[e.name].execute(e.args, { toolCallId: e.id }).then(async (Result) => (await post("/aiserver.v1.BidiService/BidiAppend", { ID: e.id, Result: String(Result) }, signedIn.accessToken)).resume());
        }
      }
    } catch (e) {
      if (!this.cancelled) return { status: "error", error: { message: String(e), code: "unavailable" } };
    }
    return this.cancelled ? { status: "cancelled" } : { status: "error", error: { message: "the stream ended", code: "unavailable" } };
  }

  wait() {
    return this.done;
  }

  async cancel() {
    this.cancelled = true;
    this.res?.destroy();
  }
}

export const Agent = {
  async create(options) {
    return { options, send: async (text, o = {}) => new Run(text, o, { options }), close() {} };
  },
};
