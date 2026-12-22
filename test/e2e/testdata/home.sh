# Runs in a sandbox (bash, as user): what programs do to files in /home that
# come from the image, now that /home is part of the overlay root. Prints
# "ok NAME" or "FAIL NAME: output" per check; "info ..." is for the reader.
# $1: files or files-old (/home on ext4: what a stop, resume and fork must keep) or tools (needs the
# internet and some GB).
cd ~
t() {
	local name=$1 out; shift
	if out=$(timeout 300 bash -c "set -eo pipefail; $*" 2>&1); then echo "ok $name"; else echo "FAIL $name: $(tail -c 600 <<<"$out" | tr '\n' '|')"; fi
}
info() { echo "info $1: $(bash -c "$2" 2>&1 | tail -n 12 | tr '\n' '|')"; }
. ~/.cargo/env 2>/dev/null

if [ "$1" != tools ]; then
info mounts 'findmnt -no TARGET,FSTYPE,OPTIONS -T /home; findmnt -rno TARGET,FSTYPE | grep -E "docker|containers|home"'
info kernel 'uname -r; sudo grep -h OVERLAY_FS /boot/config-$(uname -r); cat /sys/module/overlay/parameters/redirect_dir'
[ "$1" = files-old ] || t home-on-overlay '[ "$(stat -f -c %T ~)" = overlayfs ]'
t ownership '[ -z "$(find ~ -xdev ! -user user -print -quit)" ] && [ "$(stat -c %U:%G:%a ~)" = "$(stat -c %U:%G:%a /home/user/.)" ]'

# One device for all of /home: find -xdev, du -x, tar --one-file-system and
# rm --one-file-system skip files whose st_dev differs from their directory's.
t one-device '[ "$(find ~/.rustup -printf "%D\n" | sort -u | wc -l)" = 1 ]'
t du-x 'a=$(du -s --apparent-size ~/.rustup | cut -f1); b=$(du -sx --apparent-size ~/.rustup | cut -f1); echo $a $b; [ "$a" = "$b" ]'
t tar-one-fs 'n=$(find ~/.cargo ! -type d | wc -l); m=$(tar -C ~ --one-file-system -cf - .cargo | tar -t | grep -vc "/$"); echo $n $m; [ $n = $m ]'

# Renames, links and rewrites of files from the image.
# First rename(2) itself, while the folder is still only in the image: mv would
# copy it instead, and rustup fails.
t rename-dir-syscall 'python3 -c "import os; h=os.environ[\"HOME\"]; os.rename(h+\"/.rustup/toolchains\", h+\"/.rustup/tc\"); os.rename(h+\"/.rustup/tc\", h+\"/.rustup/toolchains\")"; rustc --version'
t rename-dir 'n=$(find ~/.rustup | wc -l); mv ~/.rustup ~/.r2; [ $(find ~/.r2 | wc -l) = $n ]; mv ~/.r2 ~/.rustup; cargo --version'
t rename-kept 'mkdir -p ~/keep; d=$(ls -d ~/.rustup/toolchains/*/lib/rustlib | head -1); cp -a --reflink=auto ~/.cargo ~/keep/cargo-copy; mv ~/.cargo ~/keep/cargo-moved; ln -s ~/keep/cargo-moved ~/.cargo; cargo --version; find ~/keep/cargo-moved | wc -l > ~/keep/count'
t hardlink 'f=$(find ~/.rustup -name "*.so" | head -1); ln $f ~/keep/link; [ $(stat -c %h ~/keep/link) = 2 ]; [ "$(stat -c %i $f)" = "$(stat -c %i ~/keep/link)" ]; cmp $f ~/keep/link'
t hardlink-write 'cp ~/.bashrc ~/keep/a; ln ~/keep/a ~/keep/b; echo x >> ~/keep/b; cmp ~/keep/a ~/keep/b'
t append-image-file 'i=$(stat -c %i ~/.profile); echo "# home test" >> ~/.profile; tail -1 ~/.profile | grep -q "home test"; [ $i = $(stat -c %i ~/.profile) ]'
t delete-recreate-dir 'rm -rf ~/keep/cargo-copy/bin; mkdir ~/keep/cargo-copy/bin; [ -z "$(ls -A ~/keep/cargo-copy/bin)" ]'
t replace-image-dir 'd=$(ls -d ~/.rustup/toolchains/*/share | head -1); rm -rf $d; mkdir $d; [ -z "$(ls -A $d)" ]; touch $d/new; [ "$(ls -A $d)" = new ]'
t xattr-acl-times 'python3 -c "
import os; p=os.path.expanduser(\"~/.profile\"); os.setxattr(p,\"user.t\",b\"1\"); assert os.getxattr(p,\"user.t\")==b\"1\"; os.utime(p,(1,2)); assert os.stat(p).st_mtime==2"'
t file-apis 'python3 - <<P
import os, fcntl, mmap, tempfile
h=os.path.expanduser("~/keep/api")
fd=os.open(h, os.O_RDWR|os.O_CREAT); os.posix_fallocate(fd,0,1<<20); fcntl.flock(fd, fcntl.LOCK_EX)
m=mmap.mmap(fd,1<<20); m[:4]=b"mmap"; m.flush(); assert os.pread(fd,4,0)==b"mmap"
d=os.open(h, os.O_RDWR|os.O_DIRECT); b=mmap.mmap(-1,4096); b[:2]=b"od"; os.pwritev(d,[b],0); os.fsync(d)
P'
info o-tmpfile 'python3 -c "
import os; t=os.open(os.path.expanduser(\"~/keep\"), os.O_TMPFILE|os.O_RDWR); os.write(t,b\"x\"); print(\"works\")" | tail -1'
t guide-swapfile 'f=/var/lib/containers/swapfile; sudo fallocate -l 64M $f; sudo chmod 600 $f; sudo mkswap -q $f; sudo swapon $f; sudo swapoff $f; sudo rm $f'
t sqlite-wal 'python3 -c "
import sqlite3,os; c=sqlite3.connect(os.path.expanduser(\"~/keep/db\")); c.execute(\"pragma journal_mode=wal\"); c.execute(\"create table if not exists t(x)\"); c.executemany(\"insert into t values(?)\",[(i,) for i in range(9999)]); c.commit()"'
t inotify-new-file 'python3 - <<P
import ctypes, os, struct
l=ctypes.CDLL(None); i=l.inotify_init(); d=os.path.expanduser("~/keep").encode(); assert l.inotify_add_watch(i,d,0x100)>0
open(d+b"/watched","w").close(); assert b"watched" in os.read(i,4096)
P'
info inotify-image-file 'python3 - <<P
import ctypes, os, select
l=ctypes.CDLL(None); i=l.inotify_init(); p=os.path.expanduser("~/.bash_logout").encode(); l.inotify_add_watch(i,p,0x2)
open(p,"a").write("#x\n"); print("event" if select.select([i],[],[],1)[0] else "no event for the first write (overlayfs)")
P'

sync

else # tools
t cargo-build 'mkdir -p ~/src; cd ~/src; rm -rf hello; cargo new -q hello; cd hello; echo "itoa = \"1\"" >> Cargo.toml; echo "fn main(){println!(\"{}\", itoa::Buffer::new().format(7));}" > src/main.rs; [ "$(cargo run -q --release)" = 7 ]'
t npm 'mkdir -p ~/src/n; cd ~/src/n; npm init -y; npm install --no-audit --no-fund left-pad typescript; npx tsc --version; mv node_modules nm2; mv nm2 node_modules; node -e "require(\"left-pad\")"'
t git 'cd ~/src/hello; git init -q . ; git -c user.name=t -c user.email=t@example.com commit -qam x --allow-empty; git status --short; git gc -q'
t rustup-component 'rustup set profile minimal; rustup component remove rustfmt; rustup component add rustfmt; cargo fmt --version'
t rustup-update 'rustup update --no-self-update; cargo --version'
t rustup-self-update 'rustup self update; rustup --version'
info rustup 'rustup toolchain list -v; du -sh ~/.rustup'

# Containers.
t docker-root 'docker info -f "{{.Driver}}"; docker run --name kept -v ~/src:/src alpine sh -c "ls /src/hello && echo hi > /src/from-docker"; [ -f ~/src/from-docker ]'
t docker-build 'cd ~/src/hello; printf "FROM alpine\nCOPY src /s\nRUN ls /s/main.rs\n" > Dockerfile; docker build -q .'
info nested-overlay 'mkdir -p ~/o/{u,w,m}; sudo mount -t overlay overlay -o lowerdir=/etc,upperdir=$HOME/o/u,workdir=$HOME/o/w ~/o/m && echo works; sudo umount ~/o/m; echo; unshare -Urm mount -t overlay overlay -o lowerdir=/etc,upperdir=$HOME/o/u,workdir=$HOME/o/w ~/o/m && echo works unprivileged'
info podman 'command -v podman dockerd-rootless.sh fuse-overlayfs buildah || echo none in the image'

# Space.
t fstrim 'sudo fstrim -av'
info space 'df -h ~ /var/lib/docker; sudo fstrim -av'
fi
echo done
