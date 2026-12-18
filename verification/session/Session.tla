----------------------------- MODULE Session -----------------------------
EXTENDS Naturals
CONSTANT Fault
Callers == {1, 2}
Modes == {"plain", "input", "rotate"}

VARIABLES mode, phase, target, live, generation, opening, closing, sent,
          late, closeTarget, staleIdle
vars == <<mode, phase, target, live, generation, opening, closing, sent,
          late, closeTarget, staleIdle>>

Init ==
    /\ mode \in [Callers -> Modes]
    /\ phase = [i \in Callers |-> "new"]
    /\ target = [i \in Callers |-> 0]
    /\ live = 0 /\ generation = 0 /\ opening = 0 /\ closing = FALSE
    /\ sent = [i \in Callers |-> 0]
    /\ late = FALSE /\ closeTarget = 0 /\ staleIdle = FALSE

Owner == {i \in Callers : phase[i] = "open"}
After(i) == IF mode[i] = "input" THEN "ready" ELSE "done"
Exclusive(i) == mode[i] = "rotate" \/ \E j \in Owner : mode[j] = "rotate"

Request(i) ==
    /\ phase[i] = "new"
    /\ UNCHANGED <<mode, generation, live, closing, sent, late, closeTarget, staleIdle>>
    /\ IF closing \/ (live # 0 /\ mode[i] = "rotate") \/
          (opening > 0 /\ Exclusive(i))
       THEN /\ phase' = [phase EXCEPT ![i] = "conflict"]
            /\ UNCHANGED <<opening, target>>
       ELSE IF opening > 0
       THEN /\ phase' = [phase EXCEPT ![i] = "wait"]
            /\ UNCHANGED <<opening, target>>
       ELSE IF live # 0
       THEN /\ phase' = [phase EXCEPT ![i] = After(i)]
            /\ target' = [target EXCEPT ![i] = live]
            /\ UNCHANGED opening
       ELSE /\ phase' = [phase EXCEPT ![i] = "open"]
            /\ opening' = 1
            /\ UNCHANGED target

DuplicateOpen ==
    /\ Fault = "double" /\ opening = 1
    /\ opening' = 2
    /\ UNCHANGED <<mode, phase, target, live, generation, closing, sent,
                   late, closeTarget, staleIdle>>

\* Completion publishes the result to waiters. They must still recheck the lane.
Complete(ok) ==
    /\ opening = 1
    /\ opening' = 0
    /\ generation' = IF ok THEN generation + 1 ELSE generation
    /\ live' = IF ok THEN generation' ELSE 0
    /\ phase' = [i \in Callers |->
          CASE i \in Owner -> IF ok THEN After(i) ELSE "failed"
            [] phase[i] = "wait" ->
                  IF Fault = "lost" THEN "blocked" ELSE "wake"
            [] OTHER -> phase[i]]
    /\ target' = [i \in Callers |->
          IF i \in Owner \/ phase[i] = "wait" THEN live' ELSE target[i]]
    /\ UNCHANGED <<mode, closing, sent, late, closeTarget, staleIdle>>

Change(i, next) ==
    /\ phase' = [phase EXCEPT ![i] = next]
    /\ UNCHANGED <<mode, target, live, generation, opening, closing, sent,
                   late, closeTarget, staleIdle>>

Cancel(i) == phase[i] = "wait" /\ Change(i, "cancelled")
Current(i) == target[i] = live /\ live # 0 /\ ~closing
Wake(i) ==
    /\ phase[i] = "wake"
    /\ Change(i, IF Current(i) THEN After(i) ELSE "failed")

Flight == {i \in Callers : phase[i] \in {"sending", "abandoned"}}
Send(i) ==
    /\ phase[i] = "ready"
    /\ IF ~Current(i) THEN Change(i, "unsent")
       ELSE /\ Flight = {}
            /\ phase' = [phase EXCEPT ![i] = "sending"]
            /\ sent' = [sent EXCEPT ![i] = @ + 1]
            /\ UNCHANGED <<mode, target, live, generation, opening, closing,
                           late, closeTarget, staleIdle>>
Leave(i) == phase[i] = "sending" /\ Change(i, "abandoned")
Reply(i) ==
    /\ i \in Flight
    /\ Change(i, IF Fault = "replay" THEN "ready" ELSE "done")

BeginClose ==
    /\ live # 0 /\ ~closing
    /\ closing' = TRUE /\ closeTarget' = live
    /\ UNCHANGED <<mode, phase, target, live, generation, opening, sent,
                   late, staleIdle>>
FinishClose ==
    /\ closing /\ Flight = {}
    /\ live' = 0 /\ closing' = FALSE
    /\ UNCHANGED <<mode, phase, target, generation, opening, sent,
                   late, closeTarget, staleIdle>>
LateClose ==
    /\ live = 2 /\ ~closing /\ ~late
    /\ late' = TRUE
    /\ staleIdle' = (Fault = "staleIdle")
    /\ closeTarget' = 1
    /\ closing' = (Fault = "late" \/ closeTarget' = live)
    /\ UNCHANGED <<mode, phase, target, live, generation, opening, sent>>

Progress == \/ \E ok \in BOOLEAN : Complete(ok)
            \/ FinishClose
            \/ \E i \in Callers : Request(i) \/ Wake(i) \/ Send(i) \/ Reply(i)
Next == \/ Progress \/ BeginClose \/ LateClose \/ DuplicateOpen
        \/ \E i \in Callers : Cancel(i) \/ Leave(i)
        \/ UNCHANGED vars
Spec == Init /\ [][Next]_vars /\ WF_vars(Progress)
UniqueOwner == opening + (IF live = 0 THEN 0 ELSE 1) <= 1
RotationExclusive == \A i \in Callers : phase[i] = "wait" => ~Exclusive(i)
GenerationSafe == (closing => closeTarget = live) /\ \A i \in Flight : target[i] = live
CurrentState == ~staleIdle
NoReplay == \A i \in Callers : sent[i] <= (IF mode[i] = "input" THEN 1 ELSE 0)
Settled == \A i \in Callers : phase[i] \in {"done","conflict","failed","cancelled","unsent"}
Terminates == <>[] (Settled /\ ~closing)
=============================================================================
