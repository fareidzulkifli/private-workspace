# Bug fix task list

Found in the code review of 2026-12-11. Tick each item when it's fixed and deployed.

## Fix first

- [x] T1. Changing a task's status in the task modal always fails (old `completed_at` is sent along with the new status)
- [x] T2. Public share visitors are sent to `/login` after 60s (sidebar refreshes the menu on share pages)
- [x] T3. Deleting a Wallet allocation leaves a false variance (its transactions are deleted, but the balance isn't put back)
- [x] T4. Wallet carry-forward subtracts split transactions twice
- [x] T5. Database safety settings (foreign keys, busy timeout) are lost after a cancelled query
- [x] T6. An expired session bounces between `/login` and `/dashboard`
- [x] T7. Login rate limit can be bypassed with parallel requests; password checks can use up the server's memory

## Medium

### Wallet
- [x] W1. Switching months quickly can save one month's balance into another month
- [x] W2. Review page keeps the previous month's allocation selected after changing month
- [x] W3. Updating the wallet balance books a different amount than it records, so a variance can't be cleared
- [x] W4. A split parent's amount can be edited after splitting
- [x] W5. A closed month can be deleted
- [x] W6. Transaction dates aren't limited to their month; the default date uses the server's timezone
- [x] W7. Sending `null` in an update silently sets numbers to 0 and switches to false

### Tasks and attachments
- [x] A1. Deleting a task, project or org leaves its files in R2
- [x] A2. Attachment R2 keys come from the browser unchecked, in the same bucket as backups
- [x] A3. Failed delete, done or flag toggles aren't undone or reported in the UI

### GitNote and sharing
- [x] G1. A share link can serve linked PDFs and images outside the shared folder, including links inside code blocks and HTML comments
- [x] G2. Clicking between notes quickly can show the wrong file's content
- [x] G3. A filename containing `%` crashes the page
- [x] G4. Note URLs aren't encoded (`#` and `?` in names break reload and sharing)

### Login and operations
- [x] O1. Anyone can lock the admin out by sending wrong passwords for the admin email
- [x] O2. Changing the admin password doesn't sign out existing sessions
- [x] O3. Dashboard dates follow the server's timezone instead of Malaysia time
- [x] O4. A failed deploy isn't rolled back to the previous release

## Low

- [x] L1. Holiday API is called on every dashboard load with no caching
- [x] L2. Org names with no plain English letters get an empty slug
- [x] L3. Old backups are never deleted; a second daily backup on the same day fails
- [x] L4. Private note responses are marked cacheable by shared caches
- [x] L5. Public share errors can reveal the private repo's name
- [x] L6. File list and file fetches can come from different branches; a truncated tree isn't flagged
- [x] L7. GitHub's 401 and 403 errors are passed through as the app's own status
- [x] L8. Prompt vault mangles `$$` in values and fills in placeholders inside values
- [x] L9. Reordering Wallet settings throws away unsaved template edits
- [x] L10. A user-created "Adjustment" category gets taken over by reconciliation
- [x] L11. Wallet errors come back as 400 with raw SQLite text
- [x] L12. Login and logout briefly bounce to the wrong page; a failed logout is silent
- [x] L13. Board sidebar counts sometimes don't refresh after a task change

## Notes after fixing (2026-12-11)

- **New optional settings** for `/etc/private-workspace/env`:
  - `APP_TIMEZONE`: defaults to `Asia/Kuala_Lumpur`.
  - `BACKUP_KEEP`: unset or `0` keeps every backup. Set a number, e.g. `14`, to keep only the newest backups of each tier.
- **Behaviour changes:**
  - Deleting an allocation is refused while it still has transactions.
  - Closed months can't be deleted.
  - Transaction dates must fall inside their month.
  - A split parent's amount can't be edited.
  - Wallet errors return 409 for conflicts and 500 for unexpected errors.
  - Reconcile books the counted balance minus the expected balance.
  - Changing `ADMIN_PASSWORD_HASH` signs out every existing session.
  - Org names that would clash get a `-2`, `-3`, … slug.
- **Deploys:** a failed deploy rolls back to the previous release, and a new push waits for a running deploy instead of cancelling it.
- **"Adjustment" category (L10):** this is fixed for the future, but if a category you created was already taken over in production, it stays hidden. Check with
  `SELECT id, name FROM wallet_categories WHERE system_key='reconciliation_adjustment' AND id <> 'wallet-category-reconciliation-adjustment';`
