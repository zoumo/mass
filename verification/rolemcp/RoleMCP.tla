----------------------------- MODULE RoleMCP -----------------------------
EXTENDS Naturals, FiniteSets
CONSTANT Fault

\* Representative exclusive tools plus a shared query. Go compares full lists.
Roles == {"router", "issue", "ticket"}
Subjects == {"router0", "issueA", "issueB", "ticketA", "ticketB"}
Role(b) == CASE b \in {"router0", "router1"} -> "router"
             [] b \in {"issueA", "issueB"} -> "issue"
             [] OTHER -> "ticket"
Owner(b) == CASE b \in {"router0","router1"} -> "core"
              [] b = "issueA" -> "I-A" [] b = "issueB" -> "I-B"
              [] b = "ticketA" -> "T-A" [] b = "ticketB" -> "T-B"
Parent(t) == IF t = "T-A" THEN "I-A" ELSE "I-B"
Tools(r) == {"get_internal_event"} \cup
    CASE r = "router" -> {"route_trigger_messages"}
      [] r = "issue" -> {"create_ticket", "get_ticket"}
      [] OTHER -> {"reply_issue", "get_ticket"}

VARIABLES phase, subject, path, catalog, call, query, identity,
          pending, status, discovered, authority, delivered
vars == <<phase, subject, path, catalog, call, query, identity,
          pending, status, discovered, authority, delivered>>
endpoint == <<subject, path, catalog, call, query, identity>>
recovery == <<pending, status, discovered, authority, delivered>>

Init ==
    /\ phase = "request"
    /\ subject \in Subjects
    /\ path = "none" /\ catalog = {}
    /\ call = [tool |-> "", admitted |-> FALSE]
    /\ query = [target |-> "", returned |-> FALSE]
    /\ identity = [id |-> subject, work |-> Owner(subject), meta |-> "",
                   thread |-> "", session |-> "bound", read |-> FALSE]
    /\ pending = [target |-> "", session |-> "", event |-> ""]
    /\ status = [router0 |-> "ready", router1 |-> "absent"]
    /\ discovered = [oldToken |-> "", newToken |-> ""]
    /\ authority = {} /\ delivered = {}

Request ==
    /\ phase = "request"
    /\ \E r \in Roles :
        path' = IF Role(subject) = r \/ (Fault = "path" /\ subject = "ticketA" /\ r = "issue") THEN r ELSE "denied"
    /\ phase' = IF path' = Role(subject) THEN "list" ELSE "select"
    /\ UNCHANGED <<subject, catalog, call, query, identity, recovery>>

ListTools ==
    /\ phase = "list"
    /\ catalog' = IF Fault = "catalog" /\ path = "ticket"
                  THEN Tools(path) \cup {"route_trigger_messages"} ELSE Tools(path)
    /\ phase' = "call"
    /\ UNCHANGED <<subject, path, call, query, identity, recovery>>

PrepareTool ==
    /\ phase = "call"
    /\ \E tool \in UNION {Tools(r) : r \in Roles} :
        call' = [tool |-> tool, admitted |-> tool \in catalog \/
              (Fault = "tools" /\ path = "issue" /\ tool = "route_trigger_messages")]
    /\ phase' = IF path = "issue" THEN "discover" ELSE "select"
    /\ UNCHANGED <<subject, path, catalog, query, identity, recovery>>

\* identity.meta is the client _meta.threadId input; identity.thread is the
\* server-side binding projection, which must stay independent of client meta.
Discover ==
    /\ phase = "discover"
    /\ \E meta \in {"", "client-A", "client-B"} :
        identity' = [identity EXCEPT
            !.id = IF Fault = "binding" THEN Owner(subject) ELSE subject,
            !.work = IF Fault = "work" THEN subject ELSE Owner(subject),
            !.meta = meta,
            !.thread = IF Fault = "thread" THEN meta ELSE ""]
    /\ phase' = "session"
    /\ UNCHANGED <<subject, path, catalog, call, query, recovery>>

CheckSession ==
    /\ phase = "session"
    /\ \E id \in {"bound", "foreign"} :
        identity' = [identity EXCEPT !.session = id, !.read = (id = "bound" \/ Fault = "session")]
    /\ phase' = "ticketQuery"
    /\ UNCHANGED <<subject, path, catalog, call, query, recovery>>

\* A separate get_ticket request with a matching Session.
ReadTicket ==
    /\ phase = "ticketQuery"
    /\ \E t \in {"T-A","T-B"} :
        query' = [target |-> t, returned |-> Parent(t) = Owner(subject) \/ Fault = "scope"]
    /\ phase' = "select"
    /\ UNCHANGED <<subject, path, catalog, call, identity, recovery>>

SelectBatch ==
    /\ phase = "select" /\ status.router0 = "ready"
    /\ pending' = [target |-> "router0", session |-> "original", event |-> "queued"]
    /\ phase' = "recover"
    /\ UNCHANGED <<endpoint, status, discovered, authority, delivered>>

BeginRecovery ==
    /\ phase = "recover"
    /\ status' = [status EXCEPT !.router0 = "pending"]
    /\ phase' = "replace"
    /\ UNCHANGED <<endpoint, pending, discovered, authority, delivered>>

Replace ==
    /\ phase = "replace"
    /\ status' = [router0 |-> "revoked", router1 |-> "pending"]
    /\ phase' = "ready"
    /\ UNCHANGED <<endpoint, pending, discovered, authority, delivered>>

Ready ==
    /\ phase = "ready"
    /\ status' = [status EXCEPT !.router1 = "ready"]
    /\ phase' = "authorize"
    /\ UNCHANGED <<endpoint, pending, discovered, authority, delivered>>

Discovery(b) == IF status[b] \in {"ready","pending"} THEN b ELSE ""
Authorize ==
    /\ phase = "authorize"
    /\ discovered' = [oldToken |-> Discovery(IF Fault = "stale" THEN "router1" ELSE "router0"),
                      newToken |-> Discovery("router1")]
    /\ authority' = {b \in DOMAIN status :
            status[b] = "ready" \/ (Fault = "double" /\ status[b] = "revoked")}
    /\ phase' = "dispatch"
    /\ UNCHANGED <<endpoint, pending, status, delivered>>

\* pending is the event queued for the original session before replacement.
DispatchLate ==
    /\ phase = "dispatch"
    /\ delivered' = IF status[pending.target] = "ready" \/ Fault = "late"
                    THEN {pending} ELSE {}
    /\ phase' = "done"
    /\ UNCHANGED <<endpoint, pending, status, discovered, authority>>

Next == Request \/ ListTools \/ PrepareTool \/ Discover \/ CheckSession \/ ReadTicket
        \/ SelectBatch \/ BeginRecovery \/ Replace \/ Ready \/ Authorize \/ DispatchLate
        \/ (phase = "done" /\ UNCHANGED vars)
Spec == Init /\ [][Next]_vars /\ WF_vars(Next)

PathIsolation == path \in {"none", "denied", Role(subject)}
CatalogIsolation == catalog \subseteq Tools(Role(subject))
ToolAdmission == call.admitted => call.tool \in Tools(Role(subject))
WorkIsolation == query.returned => Parent(query.target) = Owner(subject)
BindingIdentity == identity.id = subject
WorkIdentity == identity.work = Owner(subject)
ThreadIsolation == identity.thread = ""
SessionIdentity == identity.read => identity.session = "bound"
\* Ready has published the successor; the retired token must not resolve to it.
CredentialIsolation == discovered.oldToken # "router1"
SingleOwner == Cardinality(authority) <= 1
NoOldRoleDelivery == \A d \in delivered : status[d.target] = "ready"
Usable == <>(phase = "done" /\ status.router1 = "ready" /\
             discovered.newToken = "router1" /\ "router1" \in authority)
=============================================================================
