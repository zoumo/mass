import "./session-events.tsp";
import "@zoumo/agent-sdk-typespec/examples";

namespace MASS.Design.Examples;

const address: SessionEventAddress = #{
  `namespace`: "default",
  sessionName: "demo",
};

const sessionUid = "62d289d3-3bf8-49a7-ad55-8b00cc0f0f24";

@example(#{
  address: address,
  sessionUid: sessionUid,
  replayAddress: #{
    ...address,
    replay: #{ loadId: "load-1", nativeRecordId: "msg_1" },
  },
  user: #{
    key: "example-native-user-key",
    source: "native",
    root: "s1",
    kind: "unverified",
    author: "unknown",
    origin: "live",
    nativeItemId: "user_1",
  },
  coverage: #{
    ...address,
    sessionId: sessionUid,
    time: utcDateTime.fromISO("2026-10-16T10:10:00Z"),
    eventId: "9f4d48e0-8c33-4f2c-bfac-343b6d2a2cd3",
    itemId: "czE.aGlzdG9yeS1jb3ZlcmFnZQ",
    type: "session.history_coverage",
    payload: #{ status: "gap", reason: "delivery_boundary_unverified" },
  },
})
model SessionEventExamples {
  address: SessionEventAddress;
  sessionUid: AgentSDK.NonEmptyString;
  replayAddress: LegacyHistoryEventAddress;
  user: OmitProperties<AgentSDK.DialogueUser, "content">;
  coverage: HistoryCoverageEvent;
}
