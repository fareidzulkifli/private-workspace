# Bug fix task list

Found in the code review of 2026-12-11. Tick each item when it's fixed and deployed.

## Fix first

- [ ] T1. Changing a task's status in the task modal always fails (old `completed_at` is sent along with the new status)
- [ ] T2. Public share visitors are sent to `/login` after 60s (sidebar refreshes the menu on share pages)
- [ ] T3. Deleting a Wallet allocation leaves a false variance (its transactions are deleted, but the balance isn't put back)
- [ ] T4. Wallet carry-forward subtracts split transactions twice
- [ ] T5. Database safety settings (foreign keys, busy timeout) are lost after a cancelled query
- [ ] T6. An expired session bounces between `/login` and `/dashboard`
- [ ] T7. Login rate limit can be bypassed with parallel requests; password checks can use up the server's memory

## Medium

### Wallet
- [ ] W1. Switching months quickly can save one month's balance into another month
- [ ] W2. Review page keeps the previous month's allocation selected after changing month
- [ ] W3. Updating the wallet balance books a different amount than it records, so a variance can't be cleared
- [ ] W4. A split parent's amount can be edited after splitting
- [ ] W5. A closed month can be deleted
- [ ] W6. Transaction dates aren't limited to their month; the default date uses the server's timezone
- [ ] W7. Sending `null` in an update silently sets numbers to 0 and switches to false

### Tasks and attachments
- [ ] A1. Deleting a task, project or org leaves its files in R2
- [ ] A2. Attachment R2 keys come from the browser unchecked, in the same bucket as backups
- [ ] A3. Failed delete, done or flag toggles aren't undone or reported in the UI

### GitNote and sharing
- [ ] G1. A share link can serve linked PDFs and images outside the shared folder, including links inside code blocks and HTML comments
- [ ] G2. Clicking between notes quickly can show the wrong file's content
- [ ] G3. A filename containing `%` crashes the page
- [ ] G4. Note URLs aren't encoded (`#` and `?` in names break reload and sharing)

### Login and operations
- [ ] O1. Anyone can lock the admin out by sending wrong passwords for the admin email
- [ ] O2. Changing the admin password doesn't sign out existing sessions
- [ ] O3. Dashboard dates follow the server's timezone instead of Malaysia time
- [ ] O4. A failed deploy isn't rolled back to the previous release

## Low

- [ ] L1. Holiday API is called on every dashboard load with no caching
- [ ] L2. Org names with no plain English letters get an empty slug
- [ ] L3. Old backups are never deleted; a second daily backup on the same day fails
- [ ] L4. Private note responses are marked cacheable by shared caches
- [ ] L5. Public share errors can reveal the private repo's name
- [ ] L6. File list and file fetches can come from different branches; a truncated tree isn't flagged
- [ ] L7. GitHub's 401 and 403 errors are passed through as the app's own status
- [ ] L8. Prompt vault mangles `$$` in values and fills in placeholders inside values
- [ ] L9. Reordering Wallet settings throws away unsaved template edits
- [ ] L10. A user-created "Adjustment" category gets taken over by reconciliation
- [ ] L11. Wallet errors come back as 400 with raw SQLite text
- [ ] L12. Login and logout briefly bounce to the wrong page; a failed logout is silent
- [ ] L13. Board sidebar counts sometimes don't refresh after a task change
