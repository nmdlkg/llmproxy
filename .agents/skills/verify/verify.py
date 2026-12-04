#!/usr/bin/env python3
"""Drive credential sharing and weekly quota through an isolated CLIProxyAPI."""
import argparse
import hashlib
import http.client
import json
import os
from pathlib import Path
import secrets
import select
import shutil
import signal
import socket
import subprocess
import sys
import time


USER_API = '/v0/user'
CREDENTIALS = USER_API + '/credentials'
ROUTING_TESTS = (
    'TestOwnedCredentialSharingInLocalSchedulers',
    'TestLocalCreditsPoolKeepsOwnedCredentialsPrivate',
    'TestCredentialOwnerReserveDeclinesUntilReset',
    'TestClaudeSharingRequiresCurrentQuota',
    'TestCodexSharingAfterReset',
)


class VerificationError(Exception):
    pass


def check(condition, message):
    if not condition:
        raise VerificationError(message)


def write_json(path, data):
    temporary = path.with_suffix(path.suffix + '.new')
    with open(temporary, 'w', opener=opener_owner_only) as output:
        json.dump(data, output)
    temporary.replace(path)


def opener_owner_only(path, flags):
    return os.open(path, flags, 0o600)


def file_sha256(path):
    with path.open('rb') as source:
        return hashlib.file_digest(source, 'sha256').hexdigest()


class Run:
    def __init__(self, directory):
        self.directory = directory
        self.work = directory / 'work'
        self.evidence = directory / 'evidence.jsonl'
        self.binary = self.work / 'cliproxyapi'
        self.config = self.work / 'config.yaml'
        self.panel = self.work / 'user.html'
        self.state = {}

    def record(self, action, **fields):
        event = {'action': action, **fields}
        with open(self.evidence, 'a', opener=opener_owner_only) as output:
            output.write(json.dumps(event, sort_keys=True) + '\n')

    def load(self):
        check(self.work.is_dir() and not self.work.is_symlink(), 'No verification instance at the run directory')
        self.state = json.loads((self.work / 'verify-state.json').read_text())
        check(self.state['directory'] == str(self.directory), 'Run directory does not match verification state')

    def save(self):
        write_json(self.work / 'verify-state.json', self.state)

    def environment(self):
        env = {'PATH': os.defpath, 'HOME': str(self.work), 'LANG': 'C.UTF-8'}
        if self.panel.is_file():
            env['USER_PANEL_STATIC_PATH'] = str(self.panel)
        return env

    def command(self, *arguments):
        return [str(self.binary), '--config', str(self.config), '--local-model', *arguments]

    def request(self, method, path, actor, expected, body=None, *, record=True, settings=None):
        headers = {'Content-Type': 'application/json'}
        if actor:
            headers['Authorization'] = 'Bearer ' + self.state['keys'][actor]
        encoded = json.dumps(body) if body is not None else None
        conn = http.client.HTTPConnection('127.0.0.1', self.state['port'], timeout=3)
        try:
            conn.request(method, path, encoded, headers)
            response = conn.getresponse()
            status = response.status
            payload = response.read()
        finally:
            conn.close()
        if record:
            self.record('http', actor=actor, method=method, path=path, status=status, settings=settings)
        check(status == expected, f'{method} {path} as {actor} returned {status}, expected {expected}')
        return json.loads(payload)

    def launch(self, binary, panel_file):
        self.directory.mkdir(mode=0o700)
        self.work.mkdir(mode=0o700)
        self.state = {'directory': str(self.directory), 'keys': {}, 'users': {}, 'pid': None}
        self.save()
        seed = self.work / 'auths'
        seed.mkdir()
        shutil.copy2(binary, self.binary)
        if panel_file is not None:
            shutil.copyfile(panel_file, self.panel)
        with socket.socket() as reservation:
            reservation.bind(('127.0.0.1', 0))
            port = reservation.getsockname()[1]
        self.state.update(port=port, sha256=file_sha256(self.binary))
        self.save()
        write_json(self.config, {
            'host': '127.0.0.1', 'port': port, 'auth-dir': str(seed),
            # Keep provider probes for synthetic credentials on loopback.
            'proxy-url': 'http://127.0.0.1:1',
            'remote-management': {'disable-control-panel': True, 'disable-auto-update-panel': True},
            'openrouter': {'enabled': False},
            'tenancy': {
                'enabled': True, 'db-path': str(self.work / 'tenancy.db'),
                'user-panel': {'disable-auto-update': True, 'dev-mode': panel_file is not None},
                'quota': {'window': '168h', 'base-usd': {'default': 5},
                          'contribution-usd': {'claude': {'default': 8}}},
            },
        })
        admin_email = 'admin@verify.example.invalid'
        bootstrap = subprocess.run(self.command('--create-admin-user', admin_email),
                                   cwd=self.work, env=self.environment(), capture_output=True,
                                   text=True, timeout=30)
        prefix = 'UNRECOVERABLE API key (shown exactly once): cp_u_'
        keys = [line.split(': ', 1)[1] for line in bootstrap.stdout.splitlines() if line.startswith(prefix)]
        check(bootstrap.returncode == 0 and len(keys) == 1, 'The CLI did not create the test admin key')
        self.state['keys']['admin'] = keys[0]
        self.state['users']['admin'] = admin_email
        self.save()
        self.start()
        for actor in ('owner', 'comparison'):
            key = 'cp_u_' + secrets.token_urlsafe(32)
            email = f'{actor}@verify.example.invalid'
            result = self.request('POST', USER_API + '/admin/users', 'admin', 201, {
                'email': email, 'display_name': actor, 'role': 'user', 'tier': 'default',
                'key_hash': hashlib.sha256(key.encode()).hexdigest(),
            })
            check(result['user']['email'] == email and result['user']['role'] == 'user',
                  f'Admin API did not create the {actor} user')
            self.state['keys'][actor] = key
            self.state['users'][actor] = email
        self.save()
        self.record('bootstrap', users=self.state['users'], sha256=self.state['sha256'])
        self.doctor()

    def start(self):
        with open(self.work / 'server.log', 'a', opener=opener_owner_only) as log:
            process = subprocess.Popen(self.command(), cwd=self.work, env=self.environment(),
                                       stdin=subprocess.DEVNULL, stdout=log, stderr=log,
                                       start_new_session=True)
        try:
            self.state['pid'] = process.pid
            self.save()
            for _ in range(200):
                check(process.poll() is None, 'Proxy exited during startup. See work/server.log')
                try:
                    profile = self.request('GET', USER_API + '/me', 'admin', 200, record=False)
                    if profile['email'] == self.state['users']['admin'] and profile['role'] == 'admin':
                        return
                except (OSError, ValueError, VerificationError):
                    pass
                time.sleep(0.1)
            raise VerificationError('Proxy did not serve an authenticated admin profile. See work/server.log')
        except BaseException:
            if process.poll() is None:
                process.terminate()
                try:
                    process.wait(timeout=10)
                except subprocess.TimeoutExpired:
                    process.kill()
                    process.wait()
            self.state['pid'] = None
            self.save()
            raise

    def pidfd(self):
        pid = self.state['pid']
        if pid is None:
            return None
        try:
            fd = os.pidfd_open(pid)
        except ProcessLookupError:
            return None
        try:
            proc = Path('/proc') / str(pid)
            argv = (proc / 'cmdline').read_bytes().split(b'\0')
            if argv[:3] == [os.fsencode(self.binary), b'--config', os.fsencode(self.config)]:
                return fd
        except FileNotFoundError:
            pass
        os.close(fd)
        return None

    def stop(self):
        fd = self.pidfd()
        if fd is not None:
            try:
                exited = select.poll()
                exited.register(fd, select.POLLIN)
                try:
                    signal.pidfd_send_signal(fd, signal.SIGTERM)
                    if not exited.poll(10_000):
                        signal.pidfd_send_signal(fd, signal.SIGKILL)
                        check(exited.poll(5_000), 'Verification proxy is still running')
                except ProcessLookupError:
                    pass
            finally:
                os.close(fd)
        self.state['pid'] = None
        self.save()

    def doctor(self):
        fd = self.pidfd()
        check(fd is not None, 'The verification proxy is not running')
        os.close(fd)
        check(file_sha256(self.binary) == self.state['sha256'], 'The proxy binary has changed since launch')
        for actor, email in self.state['users'].items():
            profile = self.request('GET', USER_API + '/me', actor, 200, record=False)
            role = 'admin' if actor == 'admin' else 'user'
            check((profile['email'], profile['role']) == (email, role), f'Unexpected identity for {actor}')
        self.record('doctor', status='ready', sha256=self.state['sha256'],
                    users=list(self.state['users']), endpoint=f"http://127.0.0.1:{self.state['port']}")

    def upload(self, name, actor='owner', expected=201):
        return self.request('POST', f'{CREDENTIALS}?name={name}', actor, expected, {
            'type': 'claude', 'email': 'claude@verify.example.invalid',
            'access_token': 'synthetic-' + secrets.token_urlsafe(24),
        })

    def list_credentials(self, actor):
        return self.request('GET', CREDENTIALS, actor, 200)['credentials']

    def credential(self, name, *, shared, cap, actor='owner'):
        credentials = self.list_credentials(actor)
        matches = [item for item in credentials if item['id'] == name]
        check(len(matches) == 1, f'{actor} does not have exactly one {name}')
        row = matches[0]
        self.record('credential state', actor=actor, name=name, shared=row.get('shared'),
                    share_cap_percent=row.get('share_cap_percent'), note_present=bool(row.get('note')))
        check(row.get('shared') is shared and row.get('share_cap_percent') == cap,
              f'{name} should have shared={shared} and share_cap_percent={cap}')
        return row

    def check_hidden(self, name, actor):
        visible = any(row['id'] == name for row in self.list_credentials(actor))
        self.record('credential visibility', actor=actor, name=name, visible=visible)
        check(not visible, f'{name} should be absent from the {actor} credential list')

    def patch(self, name, **settings):
        self.request('PATCH', f'{CREDENTIALS}/{name}', 'owner', 200, settings, settings=settings)

    def ownership(self):
        name = f'ownership-{secrets.token_hex(4)}.json'
        created = self.upload(name)['credential']
        check(created['id'] == name and 'access_token' not in created, 'Unexpected credential upload response')
        self.patch(name, note='Owner can edit')
        check(self.credential(name, shared=False, cap=100).get('note') == 'Owner can edit', 'Owner note did not persist')
        self.check_hidden(name, 'comparison')
        self.request('PATCH', f'{CREDENTIALS}/{name}', 'comparison', 404,
                     {'shared': True, 'share_cap_percent': 50}, settings={'shared': True, 'share_cap_percent': 50})
        self.request('DELETE', f'{CREDENTIALS}/{name}', 'comparison', 404)
        self.credential(name, shared=False, cap=100)
        self.request('DELETE', f'{CREDENTIALS}/{name}', 'owner', 200)
        self.check_hidden(name, 'owner')

    def restart(self):
        self.stop()
        self.start()
        self.record('restart', status='ready')

    def sharing(self):
        name = f'sharing-{secrets.token_hex(4)}.json'
        self.upload(name)
        self.patch(name, shared=True)
        stored = json.loads((self.work / 'auths' / name).read_text())
        check(stored.get('shared') is True and 'share_cap_percent' not in stored,
              'The legacy credential fixture must be shared with no saved cap')
        self.record('legacy credential file', name=name, shared=True, cap_present=False)
        self.restart()
        self.credential(name, shared=True, cap=100)
        for cap in (50, 75, 100):
            self.patch(name, share_cap_percent=cap)
            self.credential(name, shared=True, cap=cap)
        self.patch(name, shared=False, share_cap_percent=75)
        self.credential(name, shared=False, cap=75)
        self.restart()
        self.credential(name, shared=False, cap=75)
        self.patch(name, shared=True)
        self.credential(name, shared=True, cap=75)
        invalid = {'shared': False, 'share_cap_percent': 25}
        self.request('PATCH', f'{CREDENTIALS}/{name}', 'owner', 400, invalid, settings=invalid)
        self.credential(name, shared=True, cap=75)
        self.check_hidden(name, 'comparison')
        self.request('DELETE', f'{CREDENTIALS}/{name}', 'owner', 200)

    def weekly_quota(self, actor, credit):
        quota = self.request('GET', USER_API + '/me', actor, 200)['quota']
        composition = quota['composition']
        observed = {'window': quota['window'], 'mode': quota['mode'], 'limit': quota['limit'],
                    'base': composition['base'], 'contribution': composition['contribution'],
                    'credentials': composition['contributing_credentials']}
        self.record('quota state', actor=actor, **observed)
        check(observed == {'window': '168h0m0s', 'mode': 'rolling', 'limit': f'${5 + credit}.00',
                           'base': '$5.00', 'contribution': f'${credit}.00', 'credentials': int(credit > 0)},
              f'{actor} did not get the expected ${credit}.00 weekly credit')

    def credit(self):
        name = f'credit-{secrets.token_hex(4)}.json'
        self.weekly_quota('owner', 0)
        self.upload(name)
        self.weekly_quota('owner', 0)
        self.patch(name, shared=True, share_cap_percent=50)
        self.weekly_quota('owner', 4)
        self.patch(name, share_cap_percent=75)
        self.weekly_quota('owner', 6)
        self.patch(name, share_cap_percent=100)
        self.weekly_quota('owner', 8)
        self.weekly_quota('comparison', 0)
        self.patch(name, shared=False)
        self.credential(name, shared=False, cap=100)
        self.weekly_quota('owner', 0)
        self.patch(name, shared=True)
        self.weekly_quota('owner', 8)
        self.request('DELETE', f'{CREDENTIALS}/{name}', 'owner', 200)
        self.weekly_quota('owner', 0)

    def routing(self, repo):
        names = '^(' + '|'.join(ROUTING_TESTS) + ')$'
        result = subprocess.run(['go', 'test', '-json', '-count=1', '-run', names, './sdk/cliproxy/auth'],
                                cwd=repo, capture_output=True, text=True)
        passed = set()
        for line in result.stdout.splitlines():
            event = json.loads(line)
            if event.get('Action') == 'pass' and event.get('Test') in ROUTING_TESTS:
                passed.add(event['Test'])
        self.record('go test', package='./sdk/cliproxy/auth', passed=sorted(passed), exit_code=result.returncode)
        check(result.returncode == 0 and passed == set(ROUTING_TESTS),
              'Routing tests did not all pass. Run the Go command in the sharing feature map for diagnostics')


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--run-dir', type=Path, required=True)
    commands = parser.add_subparsers(dest='command', required=True)
    launch = commands.add_parser('launch')
    launch.add_argument('--binary', type=Path, required=True)
    launch.add_argument('--panel-file', type=Path)
    commands.add_parser('doctor')
    drive = commands.add_parser('drive')
    drive.add_argument('feature', choices=('all', 'ownership', 'sharing', 'credit', 'routing'))
    drive.add_argument('--source', type=Path, default=Path(__file__).resolve().parents[3],
                       help='source checkout for routing tests when it differs from the driver checkout')
    commands.add_parser('evidence')
    commands.add_parser('cleanup')
    args = parser.parse_args()

    run = Run(args.run_dir.resolve())
    os.umask(0o077)
    try:
        if args.command == 'evidence':
            print(run.evidence.read_text(), end='')
        elif args.command == 'launch':
            run.launch(args.binary.resolve(strict=True), args.panel_file)
            print(f'Ready at 127.0.0.1:{run.state["port"]}')
        else:
            run.load()
            if args.command == 'cleanup':
                run.stop()
                shutil.rmtree(run.work)
                run.record('cleanup', status='removed disposable state')
            elif args.command == 'doctor':
                run.doctor()
                print('Ready. The launched build and all three user identities match')
            else:
                run.doctor()
                features = ('ownership', 'sharing', 'credit') if args.feature == 'all' else (args.feature,)
                for feature in features:
                    try:
                        if feature == 'routing':
                            run.routing(args.source)
                        else:
                            getattr(run, feature)()
                    except BaseException:
                        run.record('feature', feature=feature, status='failed')
                        raise
                    run.record('feature', feature=feature, status='passed')
                    print(f'PASS {feature}')
    except (VerificationError, OSError, ValueError, KeyError, subprocess.SubprocessError) as error:
        print(f'Verification failed: {error}', file=sys.stderr)
        return 1
    return 0


if __name__ == '__main__':
    sys.exit(main())
