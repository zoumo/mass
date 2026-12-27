# Shared socket retirement

`owner.lock` serializes cooperating launchers and the daemon. It does not
prevent another process with the same UID from changing the socket pathname.
In particular, checking an inode and unlinking its name are not one operation.

On Linux and macOS, cleanup first moves the candidate into the private,
mode-0700 `run/.q` directory using a no-replace rename. An existing retirement
slot is never overwritten. Cleanup checks the inode that actually moved, not
just the one seen at the original name. If the candidate differs, cleanup
returns an error and restores it without overwriting any new arrival. If the
original name is occupied, both nodes are preserved and the error identifies
the retained path. The original name can be briefly absent during this exchange.

Before starting a daemon, discovery checks the public retirement slot and
the current receipt's anchor slot under the same owner lock. A confirmed
interrupted retirement can finish; an unmatched candidate is restored without
replacement or left in place on conflict, and discovery refuses to start.
An interrupted retirement for a legacy unanchored receipt is not evidence of
ownership: rename can change ctime, so discovery restores the candidate without
replacement and refuses rather than deleting it. A killed process can leave
unrecorded private anchors or their slots; no later instance deletes those
without a matching receipt.

The kernel guarantees that a no-replace move does not clobber its destination.
Neither platform supplies compare-and-unlink for socket inodes. Final unlink
is confined to the checked retirement directory, through its open directory
descriptor. This protects against replacement at the public or anchor name;
it assumes other same-UID processes do not edit retirement slots or tamper
with the private ownership records. File mode 0700 is not isolation from a
process with the same UID. Filesystems without the required no-replace rename
fail closed; there is no check-then-unlink fallback.
