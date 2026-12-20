----------------------------- MODULE RoleMCP -----------------------------
EXTENDS Naturals, FiniteSets

CONSTANT Fault

Roles == {"router", "issue", "ticket"}
Paths == {"/apis/mcp/router", "/apis/mcp/issue", "/apis/mcp/ticket"}
Tools == {"list_issues", "get_issue", "get_ticket", "create_ticket"}

pathRole(p) == CASE p = "/apis/mcp/router" -> "router"
                    [] p = "/apis/mcp/issue" -> "issue"
                    [] p = "/apis/mcp/ticket" -> "ticket"
catalog(r) == CASE r = "router" -> {"list_issues"}
                    [] r = "issue" -> {"get_issue", "get_ticket", "create_ticket"}
                    [] r = "ticket" -> {"get_ticket"}

VARIABLES phase, networkAccepted, authenticated, authRole, requestPath,
          binding, credential, ownerCount, selectedTool, threadId,
          bindingThread, sessionId, observedSession, workId, observedWork,
          oldRoleActive, deliveredToOld

vars == <<phase, networkAccepted, authenticated, authRole, requestPath,
          binding, credential, ownerCount, selectedTool, threadId,
          bindingThread, sessionId, observedSession, workId, observedWork,
          oldRoleActive, deliveredToOld>>

Init ==
    /\ phase = "network"
    /\ networkAccepted = FALSE
    /\ authenticated = FALSE
    /\ authRole = "none"
    /\ requestPath = "/apis/mcp/router"
    /\ binding = "b1"
    /\ credential = "b1"
    /\ ownerCount = 1
    /\ selectedTool = ""
    /\ threadId = "thread-g1"
    /\ bindingThread = "thread-g1"
    /\ sessionId = "session-g1"
    /\ observedSession = "session-g1"
    /\ workId = "work-1"
    /\ observedWork = "work-1"
    /\ oldRoleActive = FALSE
    /\ deliveredToOld = FALSE

AcceptNetwork ==
    /\ phase = "network"
    /\ networkAccepted' = TRUE
    /\ phase' = "auth"
    /\ UNCHANGED <<authenticated, authRole, requestPath, binding, credential,
          ownerCount, selectedTool, threadId, bindingThread, sessionId,
          observedSession, workId, observedWork, oldRoleActive, deliveredToOld>>

Authenticate ==
    /\ phase = "auth" /\ networkAccepted
    /\ authenticated' = TRUE
    /\ authRole' = "router"
    /\ requestPath' = IF Fault = "path" THEN "/apis/mcp/issue" ELSE requestPath
    /\ credential' = IF Fault = "stale" THEN "old-binding" ELSE credential
    /\ phase' = "catalog"
    /\ UNCHANGED <<networkAccepted, binding, ownerCount, selectedTool,
          threadId, bindingThread, sessionId, observedSession, workId,
          observedWork, oldRoleActive, deliveredToOld>>

ListTools ==
    /\ phase = "catalog" /\ authenticated
    /\ selectedTool' = IF Fault = "tools" THEN "create_ticket" ELSE "list_issues"
    /\ phase' = "identity"
    /\ UNCHANGED <<networkAccepted, authenticated, authRole, requestPath,
          binding, credential, ownerCount, threadId, bindingThread, sessionId,
          observedSession, workId, observedWork, oldRoleActive, deliveredToOld>>

CheckIdentity ==
    /\ phase = "identity"
    /\ threadId' = IF Fault = "thread" THEN "thread-other" ELSE threadId
    /\ phase' = "replace"
    /\ UNCHANGED <<networkAccepted, authenticated, authRole, requestPath,
          binding, credential, ownerCount, selectedTool, bindingThread,
          sessionId, observedSession, workId, observedWork, oldRoleActive,
          deliveredToOld>>

ReplaceBinding ==
    /\ phase = "replace"
    /\ binding' = "b2"
    /\ credential' = "b2"
    /\ ownerCount' = 1
    /\ bindingThread' = "thread-g2"
    /\ sessionId' = "session-g2"
    /\ observedSession' = "session-g2"
    /\ workId' = "work-1"
    /\ observedWork' = "work-1"
    /\ threadId' = IF Fault = "thread" THEN threadId ELSE "thread-g2"
    /\ phase' = "recovering"
    /\ UNCHANGED <<networkAccepted, authenticated, authRole, requestPath,
          selectedTool, oldRoleActive, deliveredToOld>>

PublishReplacement ==
    /\ phase = "recovering"
    /\ ownerCount' = IF Fault = "double" THEN 2 ELSE 1
    /\ phase' = "closing"
    /\ UNCHANGED <<networkAccepted, authenticated, authRole, requestPath,
          binding, credential, selectedTool, threadId, bindingThread,
          sessionId, observedSession, workId, observedWork, oldRoleActive,
          deliveredToOld>>

CloseOldRole ==
    /\ phase = "closing"
    /\ oldRoleActive' = FALSE
    /\ deliveredToOld' = FALSE
    /\ phase' = "done"
    /\ UNCHANGED <<networkAccepted, authenticated, authRole, requestPath,
          binding, credential, ownerCount, selectedTool, threadId,
          bindingThread, sessionId, observedSession, workId, observedWork>>

LateRequest ==
    /\ phase = "closing"
    /\ Fault = "late"
    /\ oldRoleActive' = TRUE
    /\ deliveredToOld' = TRUE
    /\ phase' = "done"
    /\ UNCHANGED <<networkAccepted, authenticated, authRole, requestPath,
          binding, credential, ownerCount, selectedTool, threadId,
          bindingThread, sessionId, observedSession, workId, observedWork>>

Progress == AcceptNetwork \/ Authenticate \/ ListTools \/ CheckIdentity \/
            ReplaceBinding \/ PublishReplacement \/ CloseOldRole \/ LateRequest
Next == Progress \/ UNCHANGED vars

Spec == Init /\ [][Next]_vars /\ WF_vars(Progress)

PathIsolation == authenticated => pathRole(requestPath) = authRole
CredentialIsolation == credential = binding
BindingToolIsolation == selectedTool = "" \/ selectedTool \in catalog(authRole)
IdentityConsistency == /\ threadId = bindingThread
                      /\ observedSession = sessionId
                      /\ observedWork = workId
SingleOwner == ownerCount = 1
NoOldRoleDelivery == /\ ~oldRoleActive
                       /\ ~deliveredToOld
Usable == <>(phase = "done" /\ SingleOwner /\ NoOldRoleDelivery)
=============================================================================
