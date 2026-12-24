// A receiver for the webhooks plugin: two hook handlers in a service of their
// own. It needs Node.js and no packages. config.yaml names the hook points that
// Behemoth sends here:
//
//   - auth.signUp.before is a callout. A sign-up waits for the answer, which
//     refuses the email addresses of one domain.
//   - data.user.created is an event. It comes after a user was created.
import { createHmac, timingSafeEqual } from "node:crypto";
import { readFileSync } from "node:fs";
import { createServer } from "node:http";

const blockedDomain = process.env.BLOCKED_DOMAIN ?? "example.net";

// The secret is whsec_ and the key in base64. Behemoth signs with the same one.
const secret = readFileSync(process.env.SECRET_FILE, "utf8").trim();
const key = Buffer.from(secret.replace(/^whsec_/, ""), "base64");

// isSigned checks the signature over the bytes of the body, and that the
// request is at most five minutes old, so that nobody can send an old one again.
function isSigned(headers, body) {
  const id = headers["webhook-id"];
  const timestamp = headers["webhook-timestamp"];
  const age = Math.abs(Date.now() / 1000 - Number(timestamp));
  if (!id || !(age <= 300)) return false;
  const want = createHmac("sha256", key).update(`${id}.${timestamp}.`).update(body).digest();
  // There is one signature for each version of the secret, separated by spaces.
  return (headers["webhook-signature"] ?? "").split(" ").some((signature) => {
    const [version, value = ""] = signature.split(",");
    const got = Buffer.from(value, "base64");
    return version === "v1" && got.length === want.length && timingSafeEqual(got, want);
  });
}

function signUp({ payload }) {
  if (String(payload.email ?? "").trim().toLowerCase().endsWith(`@${blockedDomain}`)) {
    return { action: "reject", code: "blocked_domain", message: `Use an address outside ${blockedDomain}.` };
  }
  return { action: "continue" };
}

// An event can come twice, under the same id. A real receiver keeps the ids in
// its database for a week. These are gone when the receiver restarts.
const handled = new Set();

function userCreated(id, { user }) {
  if (handled.has(id)) return;
  handled.add(id);
  console.log(`new user: ${user.email} (${user.id})`);
}

async function handle(request, response) {
  const chunks = [];
  for await (const chunk of request) chunks.push(chunk);
  const body = Buffer.concat(chunks);
  if (!isSigned(request.headers, body)) {
    response.writeHead(401).end();
    return;
  }
  const { type, data } = JSON.parse(body);
  switch (type) {
    case "auth.signUp.before":
      response.writeHead(200, { "Content-Type": "application/json" }).end(JSON.stringify(signUp(data)));
      return;
    case "data.user.created":
      userCreated(request.headers["webhook-id"], data);
      response.writeHead(204).end();
      return;
  }
  // An answer other than 2xx makes Behemoth send an event again, for days.
  console.log(`no handler for ${type}`);
  response.writeHead(404).end();
}

const server = createServer((request, response) => {
  // It fails when a connection breaks in the middle of a body, for example.
  handle(request, response).catch((error) => {
    console.error(error.message);
    if (!response.headersSent) response.writeHead(500);
    response.end();
  });
});

server.listen(3000, process.env.ADDRESS ?? "127.0.0.1", () => console.log("listening on port 3000"));
