# Security policy

This policy covers [Kosztyk/filebrowser](https://github.com/Kosztyk/filebrowser). Its release history is separate from the archived [upstream project](https://github.com/filebrowser/filebrowser). Review the [upstream advisories](https://github.com/filebrowser/filebrowser/security/advisories) as well as this fork's [security page](https://github.com/Kosztyk/filebrowser/security). A passing build or dependency scan carries no guarantee that a deployment is secure.

## Report a vulnerability

Use **Report a vulnerability** on this repository's [Security page](https://github.com/Kosztyk/filebrowser/security) if available. If private reporting is unavailable, ask the maintainer for a private channel in a public issue without posting sensitive details. Include the fork version, commit, configuration with secrets removed, impact and minimal steps using disposable files. Never attach credentials, databases, server logs with secrets or real user files.

## Operate safely

- Bind to a trusted interface, use TLS and require authentication. Review any public download or upload links separately. Treat anyone holding a link as a potential recipient.
- Serve a dedicated directory. Keep configuration, databases, backup archives, private keys and logs outside it. Give the service account only the access it needs. Keep shell commands and hooks disabled.
- Use short-lived tokens scoped to one folder and the minimum operations. Revoke exposed tokens and rotate leaked passwords. Keep first-run logs private.
- Restrict outbound integrations to trusted destinations. Protect the scanner, office server and storage provider from direct public access. Check skipped scans and the oversized-file policy before accepting untrusted uploads.
- Back up served files and application state together. Test recovery on an isolated copy. Running two writers on one namespace can corrupt state.
