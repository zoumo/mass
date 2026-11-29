# DWS Trigger discussions

The DWS Trigger applies the configured `prefix`, `contains`, and `regex` rules to ordinary messages. A matching message starts a discussion identified by its source, account, conversation, and native message ID.

A quoted reply joins the original discussion. The Trigger first checks its local record of confirmed submissions. On a miss, it reads the quoted messages from DWS to find the root. A reply bypasses text matching after the Trigger has confirmed a submission in that discussion. If nobody in the discussion has been forwarded, the reply can start work by matching its own text. It still uses the root message ID for its Thread.

If DWS cannot establish the root within the lookup budget, a reply that matches its own text starts an independent Thread. The Trigger records the resolution outcome in its diagnostics.

## State for this version

Use a fresh DWS state directory for SQLite schema v5. The standalone Trigger derives its state path as `trigger-state/dws.sqlite` beside its configuration file. The local forwarding index starts empty. Keep the previous state directory if you need its history.

The Trigger writes the confirmed forwarding record and clears or settles the queue entry in one SQLite transaction. An interrupted submission retries with the prepared message and Thread ID. The forwarding index contains message identities and an input digest.
