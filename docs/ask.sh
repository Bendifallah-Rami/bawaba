#!/usr/bin/env bash
# Sends one streaming request and shows the words as they arrive, with the name
# of the model that answers.
#
# Usage: bash docs/ask.sh smart "$BAWABA_KEY"
set -euo pipefail

model=$1
key=${2:-${BAWABA_KEY:-}}
url=${BAWABA_URL:-http://localhost:8080/v1/chat/completions}
body='{"model":"'$model'","stream":true,"max_tokens":100,"messages":[{"role":"user","content":"Say hello"}]}'

started=false
curl --silent --no-buffer --write-out '\nHTTP %{http_code}\n' "$url" \
  -H "Authorization: Bearer $key" -H "Content-Type: application/json" -d "$body" |
  while IFS= read -r line; do
    if [[ $line =~ \"content\":\"([^\"]*)\" ]]; then
      word=${BASH_REMATCH[1]}
      if [[ $started = false && $line =~ \"model\":\"([^\"]*)\" ]]; then
        printf '[%s] ' "${BASH_REMATCH[1]}"
        started=true
      fi
      printf '%s' "$word"
    elif [[ $line = HTTP* ]]; then
      [[ $started = true ]] && echo
      echo "$line"
    elif [[ $line = *'"error"'* ]]; then
      printf ' %s' "$line"
    fi
  done
