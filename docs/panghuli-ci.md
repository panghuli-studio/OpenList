# Continuous integration

Upstream synchronization runs weekly or on explicit dispatch. Fork validation
and release workflows retain their existing tests and publication gates.
Disabled upstream workflows remain disabled.

If dispatch returns `Actions has been disabled for this repository` while the
repository permissions API reports `enabled=true`, inspect the repository's
Actions page. GitHub can separately suspend execution on a fork to prevent
unnecessary inherited workflows. Use the page's re-enable control, confirm that
the inherited workflows still show Disabled, and run `panghuli ci` against the
PR branch. Both `test` and `build` must pass before merging; changing the
permissions API flag alone does not clear this fork suspension.
