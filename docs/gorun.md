# Purging with Gorun

[Gorun](https://go-run.dev) can run the purge every day at 03:30. The files are in `integrations/gorun`.

1. Set `CLIPVAULT_WEBHOOK_TOKEN` to the same value for ClipVault and for Gorun. Set `CLIPVAULT_URL` for Gorun if ClipVault isn't at `http://127.0.0.1:8090`.
2. Copy `clipvault.toml` and `Gorunfile.example` into one folder, renaming the example to `Gorunfile`. Or merge them into your own.
3. Try it, then start the scheduler:

   ```bash
   gorun check clipvault-purge   # dry run: shows what would be deleted
   gorun run clipvault-purge     # purge now
   gorun web                     # runs the schedule
   ```

## Notes

- The purge age is `vars = { days = 14 }` in the Gorun file.
- In Docker, `127.0.0.1` is the container itself. Set `CLIPVAULT_URL` to the host's address and pass both variables with `-e`.
- To start the purge from a button or another program, add a token for the `clipvault-purge` task on Gorun's Webhooks page, then `POST` to `/hooks/<token>`.
- The check is a dry run, so a night with nothing to delete shows as *unchanged*. If ClipVault is down, `gorun check` shows *would run* and a real run fails.
