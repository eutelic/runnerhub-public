#!/usr/bin/env bash

# Set JSON_QUOTED to a JSON string containing the supplied Bash string.
# Bash strings cannot contain NUL bytes. JSON strings must contain valid UTF-8.
json_quote() {
  local value="$1"
  local character hex index

  # Reject malformed UTF-8 rather than emitting invalid JSON bytes. Do this
  # before updating the output so callers cannot consume a partial result.
  JSON_QUOTED=''
  if ! printf '%s' "$value" | iconv -f UTF-8 -t UTF-8 >/dev/null 2>&1; then
    return 1
  fi
  JSON_QUOTED='"'

  for ((index = 0; index < ${#value}; index++)); do
    character="${value:index:1}"
    case "$character" in
      '"') JSON_QUOTED+='\"' ;;
      \\) JSON_QUOTED+='\\' ;;
      *)
        printf -v hex '%02x' "'${character}"
        if ((16#$hex < 32)); then
          JSON_QUOTED+="\\u00$hex"
        else
          JSON_QUOTED+="$character"
        fi
        ;;
    esac
  done

  JSON_QUOTED+='"'
}
