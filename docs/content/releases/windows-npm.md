---
title: Install Python and TypeScript language servers on Windows
weight: 1
---

Blitz now recognizes the standard Windows npm launcher when you install Pyright
or the TypeScript language server. Both servers run through Node.js without
requiring PowerShell scripts or permission to create symbolic links.
If installation previously failed with “npm.exe not found”, retry it in
**Workspace Settings → Settings → Environment & Toolchains**.

On all platforms, the TypeScript language server installer now requests
TypeScript 6 for its bundled `tsserver.js`. This leaves your project's
TypeScript dependency unchanged.
