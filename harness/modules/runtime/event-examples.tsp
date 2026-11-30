import "./session-events.tsp";
import "@zoumo/agent-sdk-typespec/examples";

namespace MASS.Design.Examples;

const address: SessionEventAddress = #{
  `namespace`: "default",
  sessionName: "demo",
};

@example(#{
  address: address,
  replayAddress: #{
    ...address,
    replay: #{ loadId: "load-1", nativeRecordId: "user_1" },
  },
})
model SessionEventExamples {
  address: SessionEventAddress;
  replayAddress: SessionEventAddress;
}
