#!/usr/bin/env bash
# ask.sh: what new-linux.sh asks a daemon inside its machines.
#
#   ask.sh chats <list>    one turn of each chat of the list, and whose login paid: "c1 by-worker"
#   ask.sh opens <folder>  what each token of the folder opens, at the private address, from another machine and at the public one
#
# A line of the list is a chat, a model, an address, the file of its token or -, and further headers, each without a space.
turn() { # session, model, address, token file or -, curl's further words
  local session=$1 model=$2 at=$3 token=$4 agent=codex path=/v1/responses; shift 4
  case $model in claude*) agent=claude path=/v1/messages ;; esac
  [ "$token" = - ] || set -- "$@" -H "Authorization: Bearer $(cat "$token")"
  curl -sk -m 30 "$@" -H "Content-Type: application/json" -H "X-Subrouter-Agent: $agent" -H "X-Subrouter-Session: $session" \
    -d "{\"model\":\"$model\",\"stream\":true,\"max_tokens\":9,\"input\":\"turn-quick\",\"messages\":[{\"role\":\"user\",\"content\":\"turn-quick\"}]}" "$at$path"
}
case $1 in
  chats)
    while read -r session model at token more; do
      words=(); for header in $more; do words+=(-H "${header/:/: }"); done
      echo "$session $(turn "$session" "$model" "$at" "$token" "${words[@]}" | grep -o 'by-[a-z0-9]*' | head -1)"
    done < "$2" ;;
  opens)
    for door in "here 100.64.0.9 http://100.64.0.9:31415" "elsewhere 100.64.0.10 http://100.64.0.9:31415" "public 100.64.0.10 https://100.64.0.9:31416"; do
      set -- "$1" "$2" $door
      for token in - "$2"/*; do
        opened=
        [ "$(turn "opens-$3-${token##*/}" gpt-test "$5" "$token" --interface "$4" -o /dev/null -w '%{http_code}')" = 200 ] && opened="$opened turns"
        for page in accounts account-import usage-status; do
          case $3-$page in public-accounts | here-usage-status | elsewhere-usage-status) continue ;; esac # the first is no page of a box's laptop, and a named peer may read the others since
          [ "$token" = - ] && words=() || words=(-H "Authorization: Bearer $(cat "$token")")
          [ "$(curl -sk -m 10 -o /dev/null -w '%{http_code}' --interface "$4" "${words[@]}" "$5/_subrouter/$page")" = 200 ] && opened="$opened $page"
        done
        echo "$3 ${token##*/}:${opened:- nothing}"
      done
    done ;;
esac
