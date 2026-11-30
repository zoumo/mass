import "./session-events.tsp";
import "../../../tools/typespec/agent-sdk/harness/modules/agent/event-examples.tsp";

namespace MASS.Design.Examples;

const address: SessionEventAddress = #{
  `namespace`: "default",
  sessionName: "demo",
};

@example(#{
  address: address,
  historyReplay: #{
    ...address,
    sessionId: "s1",
    eventId: "c89c43a2-5f95-48da-b992-40515585c112",
    time: utcDateTime.fromISO("2026-10-21T10:00:00Z"),
    type: "session.history_replay",
    replay: #{ loadId: "load-1" },
    payload: #{
      loadId: "load-1",
      phase: "native_completed",
      retainedScope: "retained-main-chain",
      resumedSession: #{
        sessionId: "s1",
        capabilities: #{ continuedInput: true },
        effectiveFeatures: #{ agentQuestions: true, restrictLocalTools: true },
      },
      currentState: null,
    },
  },
})
model SessionEventExamples {
  address: SessionEventAddress;
  historyReplay: HistoryReplayEvent;
}
