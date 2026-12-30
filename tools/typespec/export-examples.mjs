import { readFile, writeFile } from "node:fs/promises";
import { fileURLToPath } from "node:url";
import { exampleSerialization } from "@zoumo/agent-sdk-typespec/examples";
import {
  compile,
  formatDiagnostic,
  getExamples,
  getProperty,
  NodeHost,
  serializeValueAsJson,
} from "@typespec/compiler";

const check = process.argv.includes("--check");
const input = fileURLToPath(new URL("../../harness/modules/runtime/event-examples.tsp", import.meta.url));
const output = new URL("../../massd/tests/testdata/session-events.json", import.meta.url);
const program = await compile(NodeHost, input, { noEmit: true, warningAsError: true });
if (program.diagnostics.length > 0) {
  for (const diagnostic of program.diagnostics) {
    process.stderr.write(`${formatDiagnostic(diagnostic)}\n`);
  }
  process.exit(1);
}

function example(model) {
  const examples = getExamples(program, model);
  if (examples.length !== 1) throw new Error(`Expected one ${model.name} example.`);
  return serializeValueAsJson(program, examples[0].value, model, undefined, exampleSerialization);
}

function* branchTypes(union) {
  for (const variant of union.variants.values()) {
    let type = variant.type;
    while (type.kind === "UnionVariant") type = type.type;
    if (type.kind === "Union") {
      yield* branchTypes(type);
    } else {
      const tag = getProperty(type, "type")?.type;
      if (typeof tag?.value !== "string") throw new Error(`Expected a string discriminator in ${union.name}.`);
      yield tag.value;
    }
  }
}

function checkCoverage(union, examples, allowRepeatedTypes = false) {
  const missing = new Set(branchTypes(union));
  const seen = new Set();
  for (const { type } of examples) {
    if (!missing.delete(type) && !(allowRepeatedTypes && seen.has(type))) {
      throw new Error(`Unexpected or duplicate ${union.name} example: ${type}`);
    }
    seen.add(type);
  }
  if (missing.size > 0) throw new Error(`Missing ${union.name} examples: ${[...missing].join(", ")}`);
}

const root = program.getGlobalNamespaceType();
const domain = root.namespaces.get("MASS").namespaces.get("Design");
const sdkModel = root.namespaces.get("AgentSDK").namespaces.get("Examples").models.get("EventExamples");
const sdk = example(sdkModel);
checkCoverage(getProperty(sdkModel, "events").type.indexer.value, sdk.events);
checkCoverage(getProperty(sdkModel, "contentBlocks").type.indexer.value, sdk.contentBlocks, true);

const mass = example(domain.namespaces.get("Examples").models.get("SessionEventExamples"));
const sdkUserObservation = sdk.events.find(({ type }) => type === "user.message");
const encodeCoordinate = (value) => Buffer.from(value).toString("base64url");
function sessionEvent(event) {
  const address = event.type === "agent.message" ? mass.replayAddress : mass.address;
  const sessionId = mass.sessionUid;
  if (event === sdkUserObservation) {
    return {
      ...address,
      sessionId,
      itemId: `${encodeCoordinate(event.sessionId)}.${encodeCoordinate(mass.user.key)}`,
      type: "dialogue.user",
      time: event.time,
      payload: { ...mass.user, content: event.payload.content },
      eventId: event.eventId,
    };
  }
  const itemId = event.itemId && `${encodeCoordinate(event.sessionId)}.${encodeCoordinate(event.itemId)}`;
  return { ...address, ...event, sessionId, ...(itemId && { itemId }) };
}
const preview = {
  events: [...sdk.events.map(sessionEvent), mass.coverage],
  interactionRequests: sdk.interactionRequests,
  contentBlocks: sdk.contentBlocks,
  sdkUserObservation,
};
const [sessionEventType] = program.resolveTypeReference("MASS.Design.SessionEvent");
checkCoverage(sessionEventType, preview.events);
const ids = new Set();
for (const event of preview.events) {
  if (!/^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i.test(event.eventId)) {
    throw new Error(`Invalid sample UUID: ${event.eventId}`);
  }
  if (ids.has(event.eventId)) throw new Error("Sample event UUIDs must be unique.");
  ids.add(event.eventId);
  if ("seq" in event || "_meta" in event.payload || "messageCompleted" in event.payload) {
    throw new Error(`Obsolete sample field: ${event.type}`);
  }
}
const serialized = `${JSON.stringify(preview, null, 2)}\n`;
if (check) {
  if (await readFile(output, "utf8") !== serialized) {
    throw new Error("JSON preview is stale. Run npm run examples --prefix tools/typespec.");
  }
} else {
  await writeFile(output, serialized);
}
process.stdout.write(`${check ? "Checked" : "Generated"} ${preview.events.length} event examples.\n`);
