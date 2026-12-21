// Client for the chat's control socket (/sb/sock/ctl.sock), served by the server (swbctl serve).
import crypto from "node:crypto";
import fs from "node:fs";
import http from "node:http";
import path from "node:path";
import { pipeline } from "node:stream/promises";

export const SOCK_DIR = process.env.SB_SOCK_DIR || "/sb/sock"; // (tests point it elsewhere)

// A consult agent's runner (a guest in its host chat's container: main.ts) reaches its own
// control API through the host's socket, under /consult/<id>.
export const GUEST = /^[A-Za-z0-9_-]{1,64}$/.test(process.env.SB_GUEST ?? "") ? process.env.SB_GUEST! : "";
// a workflow's write block: a guest that commits and publishes like its host (guests.ts)
export const WRITER = GUEST !== "" && process.env.SB_WRITER === "1";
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
const WORK = process.env.SB_WORK_DIR || "/work"; // (tests point it elsewhere: the server's paths say /work)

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

// ctlDownload streams a file the control API serves (GET p) into a new, empty file's descriptor
// (never through memory: a video can be gigabytes). It resolves with the HTTP status (the body
// of anything but a 200 is dropped) and rejects when the transfer breaks or comes short of
// its Content-Length.
export function ctlDownload(p: string, fd: number): Promise<number> {
  return new Promise((resolve, reject) => {
    const req = http.request({ socketPath: `${SOCK_DIR}/ctl.sock`, path: CTL_PREFIX + p, method: "GET" }, (res) => {
      if (res.statusCode !== 200) {
        res.resume();
        res.on("end", () => resolve(res.statusCode ?? 0));
        res.on("error", reject);
        return;
      }
      const want = Number(res.headers["content-length"] ?? -1);
      const out = fs.createWriteStream("", { fd, autoClose: false });
      pipeline(res, out).then(() => {
        const got = fs.fstatSync(fd).size; // (a new file: what it holds is what came)
        if (want >= 0 && got !== want) reject(new Error(`got ${got} of ${want} bytes`));
        else resolve(200);
      }, reject);
    });
    req.on("error", reject);
    req.end();
  });
}

// A file the server stored (PUT /blob): its id, type, size and name.
export interface StoredBlob {
  sha: string;
  mime: string;
  size: number;
  name: string;
}

// ctlPutFile streams a file out of the container to the server (ctl PUT /blob?name=), which
// stores it and holds it for this chat until the tool call that names it (attach,
// video_deliver) within the hour. It rejects with the server's own words ("file too large (max
// 4 GB)", "not enough disk space on the server").
export function ctlPutFile(file: string, name: string): Promise<StoredBlob> {
  return new Promise((resolve, reject) => {
    let size: number;
    let src: fs.ReadStream;
    let answered = false;
    try {
      const fd = fs.openSync(file, fs.constants.O_RDONLY);
      size = fs.fstatSync(fd).size;
      src = fs.createReadStream("", { fd });
    } catch (e) {
      return reject(e);
    }
    const req = http.request(
      {
        socketPath: `${SOCK_DIR}/ctl.sock`,
        path: `${CTL_PREFIX}/blob?name=${encodeURIComponent(name)}`,
        method: "PUT",
        headers: { "content-type": "application/octet-stream", "content-length": size },
      },
      (res) => {
        answered = true;
        const chunks: Buffer[] = [];
        res.on("data", (c: Buffer) => chunks.push(c));
        res.on("end", () => {
          let json: any = null;
          try {
            json = JSON.parse(Buffer.concat(chunks).toString("utf8"));
          } catch {}
          if (res.statusCode === 200 && json?.sha) resolve(json as StoredBlob);
          else reject(new Error(json?.error ?? `HTTP ${res.statusCode}`));
        });
        res.on("error", reject);
      },
    );
    // The server may refuse a file before it has read it all (too large, no room) and close:
    // the write then breaks while its answer is on the way. The answer is what the caller
    // reads, when it comes.
    const broke = (e: unknown) => {
      src.destroy();
      setTimeout(() => {
        if (answered) return;
        req.destroy();
        reject(e);
      }, 250);
    };
    req.on("error", broke);
    pipeline(src, req).catch(broke);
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
// back from the agent-writable workspace). Files are streamed to disk (footage can be
// gigabytes); only an image to show is fetched into memory (a few MB at most). It returns a
// note for the agent about any that couldn't be saved (the message itself still goes through).
export async function saveFiles(files: PromptFile[] | undefined, images?: Map<string, Buffer>): Promise<string> {
  const failed: string[] = [];
  for (const f of files ?? []) {
    const p = String(f.path ?? "");
    const dir = path.posix.dirname(p);
    if (!p.startsWith(ATTACHMENTS) || path.posix.normalize(p) !== p || dir.split("/").length !== 4 || !/^[0-9a-f]{64}$/.test(f.sha)) {
      failed.push(p);
      continue;
    }
    const local = WORK + p.slice("/work".length);
    try {
      const have = isFile(local); // the same file, sent before
      const wantBytes = !!(f.image && images);
      if (have && !wantBytes) continue;
      if (wantBytes) {
        let r = { status: 0, body: Buffer.alloc(0) };
        for (let i = 0; i < 3 && r.status !== 200; i++) {
          if (i) await sleep(1000);
          r = await ctlBytes(`/attachments/${f.sha}`).catch(() => r);
        }
        if (r.status !== 200) throw new Error(`HTTP ${r.status}`);
        images!.set(f.sha, r.body);
        if (have) continue;
        await writeNew(local, async (fd) => void fs.writeSync(fd, r.body));
        continue;
      }
      let err: unknown = null;
      for (let i = 0; i < 3; i++) {
        if (i) await sleep(1000);
        try {
          await writeNew(local, async (fd) => {
            const status = await ctlDownload(`/attachments/${f.sha}`, fd);
            if (status !== 200) throw new Error(`HTTP ${status}`);
          });
          err = null;
          break;
        } catch (e) {
          err = e;
        }
      }
      if (err) throw err;
    } catch (e: any) {
      failed.push(`${p} (${e?.message ?? e})`);
    }
  }
  return failed.length ? `\n\n[These attached files could not be saved: ${failed.join(", ")}]` : "";
}

// writeNew writes a file at p through write (given a new temporary file's descriptor, opened
// without following a link), then renames it into place: the agent never sees half a file,
// and a failed write leaves nothing.
async function writeNew(p: string, write: (fd: number) => Promise<void>) {
  ensureDir(WORK + "/.attachments");
  ensureDir(path.posix.dirname(p));
  const tmp = `${p}.${crypto.randomBytes(6).toString("hex")}.tmp`;
  const fd = fs.openSync(tmp, fs.constants.O_WRONLY | fs.constants.O_CREAT | fs.constants.O_EXCL | fs.constants.O_NOFOLLOW, 0o644);
  try {
    await write(fd);
    fs.fsyncSync(fd);
  } catch (e) {
    try {
      fs.closeSync(fd);
    } catch {} // (a broken stream may have closed it already)
    fs.rmSync(tmp, { force: true });
    throw e;
  }
  fs.closeSync(fd);
  fs.renameSync(tmp, p);
}
