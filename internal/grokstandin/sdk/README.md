# The stand-in for the Grok Build SDK

`index.js` has the documented API Switchboard uses of `@cursor/sdk`. To run a whole chat against
`internal/grokstandin` without an xAI account, give the test project a bootstrap script that puts
it in the real one's place:

```bash
cat > /usr/lib/switchboard/grok/node_modules/@cursor/sdk/dist/esm/index.js <<'EOF'
…the content of index.js…
EOF
```
