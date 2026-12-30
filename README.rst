Lace
====

Lace is a fast, multithreaded, asynchronous file transfer tool inspired by
rsync. It synchronizes files between local paths and remote hosts over SSH,
using a pool of workers to parallelize reads, writes, and deletes.

"Why not use Rsync?" you might ask.

No real reason. This is a hobby project I built in my spare time. Rsync is
probably the better tool, it is battle-tested, has every flag you could
imagine and is widely available.

I wrote Lace to keep my workspaces in sync between my laptop and my build
server. Verifying an already-synced tree is ~4x faster than rsync, so the
edit-on-laptop, build-on-server loop stays tight. Once files actually need
to move, throughput is bounded by the network and disk speeds rather than logic
in the tool, so the performance difference is less pronounced.

Features
--------

- **Parallel transfers**, work is sharded across goroutine workers (default:
  ``runtime.NumCPU()``, override with ``-j``).
- **Async I/O**, reads, writes, and deletes are pipelined so workers do not
  block on a single file.
- **Local and remote**, transfer between two local paths, push to a remote,
  or pull from one. Remote endpoints use the ``[user@]host[:port]:path``
  form; ``user`` and ``port`` are optional. The host is resolved with
  ``ssh -G``, so ``~/.ssh/config`` applies as it does for ``ssh``
  (``HostName``, ``User``, ``Port``, ``IdentityFile``, ``ProxyJump``,
  including ``Host`` patterns, ``Match`` and ``Include``). Keys from a
  running ``ssh-agent`` are used as well.
- **SSH-native**, remote workers are spawned over SSH; no daemon to run.
- **Dry run**, list what would change without transferring anything.

Installation
------------

Build from source:

.. code-block:: bash

        git clone https://github.com/Mattemagikern/lace.git
        cd lace
        ./.commands/install

This builds ``lace`` with embedded version metadata and installs it to
``~/.local/bin/lace``. Make sure that directory is on your ``PATH``.

To use ``lace`` against a remote host, install the binary on that host as
well, see `Setting up a Lace server`_ below for
the recommended setup.

Setting up a Lace server
------------------------

A "Lace server" is just an SSH-reachable host with the ``lace`` binary
installed somewhere on the default ``PATH``. There is no daemon to run and
no port to open beyond ``sshd``, and a stock ``sshd`` configuration is
enough: workers are spread over several SSH connections so that none
carries more than 10 sessions, the OpenSSH default for ``MaxSessions``.

1. Place the binary on the remote host
~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~

The remote ``lace`` is invoked by the client as a bare ``lace --server``
command over SSH. SSH's non-interactive shells do **not** source
``~/.bashrc`` or ``~/.profile``, so the binary must live in a directory
that is on the system-default ``PATH``, in practice that means
``/usr/bin`` or ``/usr/local/bin``, both of which require root to write.

The simplest path is to install once with root access. From a workstation that
already has the lace source tree, the bundled ``./.commands/install`` script
will build the binary, ``scp`` it to the remote, and place it in
``/usr/local/bin/lace`` with ``sudo install``:

.. code-block:: bash

        # Build and install on the remote host:
        ./.commands/install user@host

        # Optional second argument overrides the destination path:
        ./.commands/install user@host /opt/bin/lace

The SSH user must be able to run ``sudo install`` on the remote (a
passwordless sudo rule for ``install`` is enough). If you prefer to do it
by hand:

.. code-block:: bash

        scp ~/.local/bin/lace user@host:/tmp/lace
        ssh user@host 'sudo install -m 0755 /tmp/lace /usr/local/bin/lace && rm /tmp/lace'

Subsequent upgrades use the same command. Both ends of the connection
must speak the same protocol version (the number printed by
``lace --version``); builds only need reinstalling on both ends when that
number changes.

2. Verify from the client
~~~~~~~~~~~~~~~~~~~~~~~~~

Confirm the remote can find ``lace`` on the non-interactive ``PATH`` and
that its protocol number matches your local install:

.. code-block:: bash

        ssh user@host 'lace --version'
        lace --version

If the remote command prints ``lace: command not found``, the binary is
not on the system ``PATH``, go back to step 1 and install it under
``/usr/bin`` or ``/usr/local/bin``.

Usage
-----

The general form is::

        lace [options] <source> <destination>

Either side may be a local path or a remote of the form
``[user@]host[:port]:path``. Both sides being remote is not supported.
An argument with a ``/`` before its first ``:`` is a local path, so
``./notes:old`` is local.

The destination is made a mirror of the source: files that differ are
overwritten, and files missing from the source are **deleted**. Use
``--dryrun`` to preview, ``--no-delete`` to keep extra destination files,
and ``--update`` to keep destination files that are newer.

Push a directory to a remote host:

.. code-block:: bash

        lace ./src user@host:22:/var/www/site

Pull from a remote host:

.. code-block:: bash

        lace user@host:22:/var/log/app ./logs

Local-to-local copy:

.. code-block:: bash

        lace ./src ./dest

Options
-------

============================  ===========================================
``-v``, ``--verbose``         Enable debug logging.
``-j``, ``--jobs <n>``        Number of concurrent transfer workers.
``-i``, ``--ignore <pat>``    Skip paths matching ``pat``. May be given
                              more than once.
``-u``, ``--update``          Skip files that are newer on the destination.
``--no-delete``               Keep destination files that are missing
                              from the source.
``-n``, ``--dry-run``         List what would be written and deleted;
                              transfer nothing. ``--dryrun`` also works.
``--server``                  Run as a server instance (used internally
                              by the client over SSH).
``--version``                 Print version and exit.
``-h``, ``--help``            Print help and exit.
============================  ===========================================

Ignore patterns
---------------

Patterns are matched against paths relative to the transfer root, one path
segment at a time, using shell globs (``*``, ``?``, ``[...]``). A trailing
``/`` restricts the match to directories; a leading ``/`` anchors it to the
root. A pattern containing an interior ``/`` is anchored implicitly.

============================  ===========================================
``.git/``                     Any directory named ``.git``, at any depth.
``/.git/``                    Only ``<root>/.git``.
``.git``                      Any file *or* directory named ``.git``.
``*.o``                       Any ``.o`` file, at any depth.
``build/obj/``                Only ``<root>/build/obj``.
============================  ===========================================

.. code-block:: bash

        lace --ignore .git/ --ignore '*.o' ./src user@host:22:/srv/app

Patterns are also read from a ``.laceignore`` file in the root of the
local directory, one per line; blank lines and lines starting with ``#``
are skipped. They are added to any ``--ignore`` flags.

Ignored directories are pruned during the walk, so their contents are never
stat'd or sent. The same patterns are applied to both sides of the
transfer, which means ignored paths on the destination are left untouched
rather than deleted.

How it works
------------

The client walks the source tree and dispatches per-file work to a pool of
workers. Each worker holds an ``exec.Pipe``, either a local pipe
(``osexec``) or an SSH pipe that runs ``lace --server`` on the far end.
Server instances speak the same wire protocol as local workers, so the same
client logic drives both local and remote transfers.

Because the remote side is just ``lace`` invoked with ``--server``, both
ends must speak the same protocol version. The client checks this when it
connects and tells you when one side needs reinstalling.

Example use cases
-----------------

The ``tether`` script wraps lace to provide a push-build-pull workflow for
remote execution / development.
It syncs a local tree to a remote host, runs a command there, and optionally
pulls the results back.

Put a ``.tetherrc`` in the root of each project:

.. code-block:: bash

        REMOTE=buildhost
        TARGET_DIR=~/work/myproject
        IGNORE=(.git/ build/)

``tether`` uses the nearest ``.tetherrc`` in the current directory or
above. The directory holding it is the tree that gets synced, wherever in
the project you run ``tether`` from, and the command runs in the matching
remote subdirectory. Without one, the ``.tetherrc`` next to the ``tether``
script is used and the current directory is synced.
In addition to the use cases mentioned below, see ``tether --help`` for more options.

Push source to a build server and compile
~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~

Push your local source tree to the remote host and run a build command:

.. code-block:: bash

        tether make -j8

This runs ``lace`` to sync the current directory to the remote, then
executes ``make -j8`` over SSH.

Push, build, and pull results back
~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~

Use ``--pull`` to sync the remote tree back after the command finishes:

.. code-block:: bash

        tether --pull make -j8

After the build completes, the updated remote tree (e.g. compiled objects,
artifacts) is synced back to the local directory. The pull runs with
``--update --no-delete``, so files edited or created locally during the
build are left alone.

Pull only the build output
~~~~~~~~~~~~~~~~~~~~~~~~~~~

Give ``--pull`` a path, relative to the project root, to pull just that
file or directory. The ignore patterns are not applied to it, so the build
directory can be ignored on push and still be fetched:

.. code-block:: bash

        tether --pull=build/out make -j8
