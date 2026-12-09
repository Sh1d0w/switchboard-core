// Client for the chat's control socket (/sb/sock/ctl.sock), served by the server (swbctl serve).
import crypto from "node:crypto";
import fs from "node:fs";
import http from "node:http";
import path from "node:path";

export const SOCK_DIR = process.env.SB_SOCK_DIR || "/sb/sock"; // (tests point it elsewhere)

// A consult agent's runner (a guest in its host chat's container: main.ts) reaches its own
// control API through the host's socket, under /consult/<id>.
export const GUEST = /^[A-Za-z0-9_-]{1,64}$/.test(process.env.SB_GUEST ?? "") ? process.env.SB_GUEST! : "";
export const CTL_PREFIX = GUEST ? `/consult/${GUEST}` : "";

export interface CtlResponse {
  status: number;
  json: any;
}

export function ctl(method: string, path: string, body?: unknown, signal?: AbortSignal): Promise<CtlResponse> {
  return new Promise((resolve, reject) => {
    const data = body === undefined ? undefined : Buffer.from(JSON.stringify(body));
    const req = http.request(
      {
        socketPath: `${SOCK_DIR}/ctl.sock`,
        path: CTL_PREFIX + path,
        method,
        signal,
        headers: data ? { "content-type": "application/json", "content-length": data.length } : {},
      },
      (res) => {
        const chunks: Buffer[] = [];
        res.on("data", (c: Buffer) => chunks.push(c));
        res.on("end", () => {
          const text = Buffer.concat(chunks).toString("utf8");
          let json: any = null;
          if (text) {
            try {
              json = JSON.parse(text);
            } catch {
              json = { text };
            }
          }
          resolve({ status: res.statusCode ?? 0, json });
        });
        res.on("error", reject);
      },
    );
    req.on("error", reject);
    if (data) req.write(data);
    req.end();
  });
}

export const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));

// Files the user sent with a message, as the server hands them over with it.
export interface PromptFile {
  sha: string;
  path: string;
  mime?: string;
  image?: boolean;
}

const ATTACHMENTS = "/work/.attachments/";

function ctlBytes(p: string): Promise<{ status: number; body: Buffer }> {
  return new Promise((resolve, reject) => {
    const req = http.request({ socketPath: `${SOCK_DIR}/ctl.sock`, path: CTL_PREFIX + p, method: "GET" }, (res) => {
      const chunks: Buffer[] = [];
      res.on("data", (c: Buffer) => chunks.push(c));
      res.on("end", () => resolve({ status: res.statusCode ?? 0, body: Buffer.concat(chunks) }));
      res.on("error", reject);
    });
    req.on("error", reject);
    req.end();
  });
}

// A directory the runner made (or makes now): never one the agent swapped for a link.
function ensureDir(d: string) {
  try {
    const st = fs.lstatSync(d);
    if (st.isSymbolicLink() || !st.isDirectory()) throw new Error(`${d} is not a directory`);
  } catch (e: any) {
    if (e?.code !== "ENOENT") throw e;
    fs.mkdirSync(d);
  }
}

const isFile = (p: string) => {
  try {
    return fs.lstatSync(p).isFile();
  } catch {
    return false;
  }
};

// saveFiles writes the user's attachments into the workspace before the agent reads about
// them, and, given images, keeps the fetched bytes of those to show the model (never read
// back from the agent-writable workspace). It returns a note for the agent about any that
// couldn't be saved (the message itself still goes through).
export async function saveFiles(files: PromptFile[] | undefined, images?: Map<string, Buffer>): Promise<string> {
  const failed: string[] = [];
  for (const f of files ?? []) {
    const p = String(f.path ?? "");
    const dir = path.posix.dirname(p);
    if (!p.startsWith(ATTACHMENTS) || path.posix.normalize(p) !== p || dir.split("/").length !== 4 || !/^[0-9a-f]{64}$/.test(f.sha)) {
      failed.push(p);
      continue;
    }
    try {
      const have = isFile(p); // the same file, sent before
      const wantBytes = !!(f.image && images);
      if (have && !wantBytes) continue;
      let r = { status: 0, body: Buffer.alloc(0) };
      for (let i = 0; i < 3 && r.status !== 200; i++) {
        if (i) await sleep(1000);
        r = await ctlBytes(`/attachments/${f.sha}`).catch(() => r);
      }
      if (r.status !== 200) throw new Error(`HTTP ${r.status}`);
      if (wantBytes) images!.set(f.sha, r.body);
      if (have) continue;
      ensureDir(ATTACHMENTS.slice(0, -1));
      ensureDir(dir);
      const tmp = `${p}.${crypto.randomBytes(6).toString("hex")}.tmp`;
      const fd = fs.openSync(tmp, fs.constants.O_WRONLY | fs.constants.O_CREAT | fs.constants.O_EXCL | fs.constants.O_NOFOLLOW, 0o644);
      try {
        fs.writeSync(fd, r.body);
      } finally {
        fs.closeSync(fd);
      }
      fs.renameSync(tmp, p);
    } catch (e: any) {
      failed.push(`${p} (${e?.message ?? e})`);
    }
  }
  return failed.length ? `\n\n[These attached files could not be saved: ${failed.join(", ")}]` : "";
}
