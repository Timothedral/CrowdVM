# Runs in the sandbox for `crowdvm push`. argv[1] = JSON {to, by, at, nonce}. stdin = a JSON line
# {id, files: [[path, entry]], drop: {path: gone there}} + tar.gz of those files, in that order.
# An entry is "<mode> <sha256>" or "link <sha256 of the target>"; paths are %-encoded.
# When what an earlier push left here, less `drop`, plus `files`, is not the tree `id`, nothing is
# changed and the answer is what is here. Otherwise it does what unpacking the whole tree would do,
# and deletes a file of `drop` only if it is certain: the pushing folder does not have it any more
# (its value is true), the same folder pushed it, in the last push, and it is unchanged since.
# What is in the way of a push is found before anything changes.
import errno, fcntl, gzip, hashlib, json, os, shutil, stat, sys, tarfile, time
from urllib.parse import unquote_to_bytes as path

P = json.loads(sys.argv[1])
TMP = b'.crowdvm-push.tmp'  # in the pushed folder; what a killed push left, the next one replaces


class Stop(Exception): pass  # nothing has changed yet: the record stays true
class Final(Stop): pass  # unpacking everything would fail the same way


def sig(st): return [st.st_mode, st.st_size, st.st_mtime_ns, st.st_ctime_ns, st.st_ino]


def look(p, st):
    if stat.S_ISLNK(st.st_mode): return 'link ' + hashlib.sha256(os.readlink(p)).hexdigest()
    if not stat.S_ISREG(st.st_mode): return None
    try:
        with open(p, 'rb') as f: return '%o %s' % (stat.S_IMODE(st.st_mode), hashlib.file_digest(f, 'sha256').hexdigest())
    except OSError: return 'unreadable'


def unlink(p):
    try: os.unlink(p)
    except FileNotFoundError: pass


def write(f, p, m, entry, times):
    kind, digest = entry.split()
    # No room for both versions: the old one goes first, as with tar.
    if m.size + (1 << 20) > shutil.disk_usage(b'.').free: unlink(p)
    if kind == 'link':
        got = hashlib.sha256(os.fsencode(m.linkname))
        os.symlink(os.fsencode(m.linkname), TMP)
    else:
        got = hashlib.sha256()
        with open(TMP, 'wb') as out:
            src = f.extractfile(m)
            while b := src.read(1 << 20): out.write(b); got.update(b)
            os.fchmod(out.fileno(), int(kind, 8))
        # The first push keeps the times. Later ones do not: make must see
        # that a file is newer than what was built from the last version.
        if times: os.utime(TMP, (m.mtime, m.mtime))
    if got.hexdigest() != digest: raise ValueError('damaged on the way')
    os.replace(TMP, p)


def in_use(top):  # a command runs there, maybe one of an earlier push
    for pid in os.listdir(b'/proc'):
        try:
            if pid.isdigit() and int(pid) != os.getpid() and (os.readlink(b'/proc/%s/cwd' % pid) + b'/').startswith(top + b'/'): return True
        except OSError: pass  # it ended, or is not ours


def push():
    global state
    os.makedirs(P['to'], exist_ok=True)
    top = os.path.realpath(os.fsencode(P['to']))
    # Whether folder d is in this tree, and not where a link leads.
    def inside(d): return os.path.realpath(d or b'.') == os.path.join(top, d).rstrip(b'/')
    state = os.path.expanduser('~/.crowdvm/push/') + hashlib.sha256(top).hexdigest()[:16]
    os.makedirs(os.path.dirname(state), exist_ok=True)
    lock = open(state + '.lock', 'w')  # held while this process lives, a few seconds at most
    for n in range(100):
        try: fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB); break
        except BlockingIOError: time.sleep(.02)
    else: return {'busy': True}
    os.chdir(top)  # not earlier: in_use must not find a push that waits
    try:
        with open(state) as f: last = json.load(f)
    except (OSError, ValueError): last = {'by': '', 'files': {}}
    old = last['files']
    unlink(TMP)
    here, sigs = {}, {}
    for n, (e, s) in old.items():
        try: st = os.lstat(path(n))
        except OSError: continue
        sigs[n] = sig(st)
        here[n] = e if sigs[n] == s else look(path(n), st)
        if not here[n]: del here[n]

    head = json.loads(sys.stdin.buffer.readline())
    # A push whose client was killed may start only after the next one: it must not bring old files back.
    # `at` lets a live one go on, also when its computer's clock was set back.
    if last['by'] == P['by'] and last.get('at', 0) >= P['at']: return {'have': here, 'at': last['at']}
    want = {n: e for n, e in here.items() if n not in head['drop']}
    want.update(head['files'])
    if hashlib.sha256(''.join(sorted('%s\0%s\n' % x for x in want.items())).encode()).hexdigest() != head['id']: return {'have': here}

    drop = {path(n) for n, gone in head['drop'].items()
            if gone and last['by'] == P['by'] and n in here and here[n] == old[n][0] and inside(os.path.dirname(path(n)))}
    if last['by'] != P['by']: unlink(state)  # a full push would not say that this folder was here
    must, fine, skipped, dev = set(), set(), [], os.stat(b'.').st_dev
    for n, e in head['files']:
        p = path(n); parts = p.split(b'/')
        for i in range(1, len(parts)):
            d = b'/'.join(parts[:i])
            if d in drop: must.add(d); break
            if d in fine: continue
            if not os.path.lexists(d): break
            if not os.path.isdir(d): raise Final('%s is a folder here and a file in the sandbox' % os.fsdecode(d))
            # Behind a link may be another file of this push. And only within a disk is a rename one step.
            if not inside(d) or os.stat(d).st_dev != dev: raise Stop('%s is a link or a mount in the sandbox' % os.fsdecode(d))
            fine.add(d)
        else:
            if not os.path.isdir(p) or os.path.islink(p): continue
            if all(os.path.join(d, f) in drop for d, ds, fs in os.walk(p) for f in fs + [x for x in ds if os.path.islink(os.path.join(d, x))]):
                must |= {f for f in drop if f.startswith(p + b'/')}
            elif e[:4] == 'link': skipped.append(n)  # such as a node_modules installed there
            else: raise Final('%s is a file here and a folder with files in the sandbox' % os.fsdecode(p))

    if head['files'] or drop:  # what is changed here must not be another file of this push, seen through a link
        for d in {os.path.dirname(path(n)) for n in want.keys() - dict(head['files']).keys()}:
            if not inside(d) and os.path.realpath(d).startswith(top + b'/'): raise Stop('%s is a link or a mount in the sandbox' % os.fsdecode(d))

    wait = drop > must and in_use(top)
    kept, later, deleted, whole = [], [], 0, tuple(path(n) + b'/' for n in skipped)
    for n in head['drop']:
        p = path(n); d = os.path.dirname(p)
        if not os.path.lexists(p) or p.startswith(whole): continue
        if p not in drop or sig(os.lstat(p)) != sigs[n]: kept.append(n); continue
        if wait and p not in must: later.append(n); want[n] = here[n]; continue
        os.unlink(p); deleted += 1
        while d:
            try: os.rmdir(d)
            except OSError: break
            d = os.path.dirname(d)
    sent = 0
    with tarfile.open(fileobj=gzip.GzipFile(fileobj=sys.stdin.buffer), mode='r|') as tar:
        for (n, e), m in zip(head['files'], tar):
            sent += 1; p = path(n)
            if n in skipped: del want[n]; continue
            os.makedirs(os.path.dirname(p) or b'.', exist_ok=True)
            if os.path.isdir(p) and not os.path.islink(p):
                for d, _, _ in os.walk(p, topdown=False): os.rmdir(d)
            write(tar, p, m, e, not old)
            sigs[n] = None  # read again next time: somebody may have changed it already
    if sent != len(head['files']): raise ValueError('cut short')
    # A change in the same clock tick as our look would not show: such files are read again next time.
    edge = time.time_ns() - 20_000_000
    now = {'by': P['by'], 'at': P['at'], 'files': {n: [e, sigs[n] if sigs[n] and sigs[n][3] < edge else None] for n, e in want.items()}}
    try:
        with open(state + '.tmp', 'w') as f: json.dump(now, f)
        os.replace(state + '.tmp', state)
    except OSError:  # a full disk: what the old record says stays true when nothing changed
        unlink(state + '.tmp')
        if now['files'] != old: unlink(state)
    return {'kept': kept, 'skipped': skipped, 'later': later, 'deleted': deleted}


state = None
try: r = push()
except Exception as e:
    r = {'error': str(e) or type(e).__name__, 'final': isinstance(e, Final) or getattr(e, 'errno', 0) in (errno.ENOSPC, errno.EDQUOT)}
    unlink(TMP)
    if state and not isinstance(e, Stop): unlink(state)  # what is there now is anyone's
print('\0crowdvm-push %s %s' % (P['nonce'], json.dumps(r)))
sys.exit(75 if 'busy' in r else 0)
