#!/bin/sh
set -u

if [ "$#" -eq 0 ]; then
    set -- node dist-server/server-launcher.js
fi

if [ "${OPENMAUSBOT_SSHD_ENABLED:-}" != true ]; then
    exec "$@"
fi

sshd=/usr/local/bin/openmausbot-sshd
if ! "$sshd" --check; then
    printf '%s\n' 'Warning: OpenMausBot SSH preflight failed; starting without SSH.' >&2
    exec "$@"
fi

watch_sshd() {
    ssh_child_pid=
    ssh_stopping=false

    stop_ssh_child() {
        ssh_stopping=true
        if [ -n "$ssh_child_pid" ]; then
            kill -TERM "$ssh_child_pid" 2>/dev/null || :
        fi
    }

    run_ssh_child() {
        "$@" &
        ssh_child_pid=$!
        if [ "$ssh_stopping" = true ]; then
            stop_ssh_child
        fi
        wait "$ssh_child_pid" || :
        if [ "$ssh_stopping" = true ]; then
            # A trapped signal can interrupt wait before the child exits.
            trap '' TERM INT
            wait "$ssh_child_pid" || :
        fi
        ssh_child_pid=
    }

    trap stop_ssh_child TERM INT
    while [ "$ssh_stopping" = false ]; do
        run_ssh_child "$sshd"
        [ "$ssh_stopping" = false ] || break
        printf '%s\n' 'Warning: OpenMausBot SSH exited; restarting in 5 seconds.' >&2
        run_ssh_child sleep 5
    done
}

main_pid=
watchdog_pid=
shutdown_signal=
forward_shutdown() {
    shutdown_signal=$1
    if [ -n "$main_pid" ]; then
        kill -s "$shutdown_signal" "$main_pid" 2>/dev/null || :
    fi
    if [ -n "$watchdog_pid" ]; then
        kill -TERM "$watchdog_pid" 2>/dev/null || :
    fi
}

trap 'forward_shutdown TERM' TERM
trap 'forward_shutdown INT' INT
watch_sshd &
watchdog_pid=$!

# Preserve stdin and undo the shell's async SIGINT/SIGQUIT dispositions.
exec 3<&0
env --default-signal=INT,QUIT "$@" <&3 3<&- &
main_pid=$!
exec 3<&-
if [ -n "$shutdown_signal" ]; then
    forward_shutdown "$shutdown_signal"
fi

wait "$main_pid"
main_status=$?
trap '' TERM INT
kill -TERM "$watchdog_pid" 2>/dev/null || :
if [ -n "$shutdown_signal" ]; then
    wait "$main_pid"
    main_status=$?
fi
wait "$watchdog_pid" || :
exit "$main_status"
