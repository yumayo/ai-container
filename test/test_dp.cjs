'use strict';

// Dockerなしでdpの明示実行、Unix socket、HTTP upgradeを検証する。
const { test, before, after } = require('node:test');
const assert = require('node:assert/strict');
const http = require('node:http');
const fs = require('node:fs/promises');
const os = require('node:os');
const path = require('node:path');
const { spawn, spawnSync } = require('node:child_process');
const { once } = require('node:events');

let client, buildDir;
const missing = 'aicontainer-missing-command-for-test';

// テスト用バイナリは一時ディレクトリへビルドし、ソースツリーには残さない。
before(async () => {
  buildDir = await fs.mkdtemp(path.join(os.tmpdir(), 'dp-build-'));
  client = path.join(buildDir, 'dp');
  const sourceDir = path.resolve(__dirname, '../docker/aicontainer/docker-proxy-client/src');
  const result = spawnSync('go', ['build', '-trimpath', '-ldflags=-s -w', '-o', client,
    path.join(sourceDir, 'main.go'), path.join(sourceDir, 'terminal_linux.go')], {
    env: { ...process.env, CGO_ENABLED: '0' }, encoding: 'utf8',
  });
  if (result.error) throw new Error(`dp のビルドには Go が必要です。詳細: ${result.error.message}`);
  assert.equal(result.status, 0, result.stdout + result.stderr);
});

after(async () => {
  if (buildDir) await fs.rm(buildDir, { recursive: true, force: true });
});

function frame(channel, text) {
  const data = Buffer.from(text);
  const header = Buffer.alloc(8);
  header[0] = channel;
  header.writeUInt32BE(data.length, 4);
  return Buffer.concat([header, data]);
}

async function fixture(t, options = {}) {
  const dir = await fs.mkdtemp(path.join(os.tmpdir(), 'dp-'));
  const socketPath = path.join(dir, 'docker.sock');
  const calls = [];
  const sockets = new Set();
  const execs = new Map();
  const containers = options.containers || ['first', 'second'];
  const json = (res, code, value) => {
    res.writeHead(code, { 'Content-Type': 'application/json' });
    res.end(JSON.stringify(value));
  };
  const server = http.createServer(async (req, res) => {
    const chunks = [];
    for await (const chunk of req) chunks.push(chunk);
    const body = chunks.length ? JSON.parse(Buffer.concat(chunks)) : null;
    calls.push({ method: req.method, path: req.url, body });
    if (req.url === '/containers/json') {
      json(res, 200, containers.map((name) => ({ Names: [`/${name}`] })));
    } else if (/^\/containers\/[^/]+\/exec$/.test(req.url)) {
      if (options.forbidden) return json(res, 403, { message: 'コマンドは許可されていません。docker-proxy-allow を確認してください。' });
      const container = decodeURIComponent(req.url.split('/')[2]);
      const id = `exec${execs.size}`;
      execs.set(id, container);
      json(res, 201, { Id: id });
    } else if (/^\/exec\/\w+\/json$/.test(req.url)) {
      if (options.inspectError) return json(res, 500, { message: options.inspectError });
      json(res, 200, { Running: false, ExitCode: options.exitCode || 0 });
    } else if (req.url.includes('/resize?')) {
      json(res, 200, null);
    } else {
      json(res, 403, { message: `Forbidden: ${req.url}` });
    }
  });
  server.on('connection', (socket) => {
    sockets.add(socket);
    socket.once('close', () => sockets.delete(socket));
  });
  server.on('upgrade', async (req, socket, head) => {
    socket.allowHalfOpen = true;
    socket.on('error', () => {});
    const length = Number(req.headers['content-length']);
    let body = head;
    while (body.length < length) {
      const [chunk] = await once(socket, 'data');
      body = Buffer.concat([body, chunk]);
    }
    const start = JSON.parse(body.subarray(0, length));
    calls.push({ method: req.method, path: req.url, body: start });
    const container = execs.get(req.url.split('/')[2]);
    if ((options.absent || []).includes(container) || options.startError) {
      const message = options.startError || `exec: "${missing}": executable file not found in $PATH: unknown`;
      const data = JSON.stringify({ message });
      socket.end(`HTTP/1.1 500 Internal Server Error\r\nContent-Type: application/json\r\nContent-Length: ${Buffer.byteLength(data)}\r\nConnection: close\r\n\r\n${data}`);
      return;
    }
    socket.write(options.http200
      ? 'HTTP/1.1 200 OK\r\nContent-Type: application/vnd.docker.raw-stream\r\nConnection: close\r\n\r\n'
      : 'HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n');
    if (options.waitForSignal) {
      socket.write(frame(1, 'ready\n'));
    } else if (options.echoInput) {
      const input = [body.subarray(length)];
      socket.on('data', (chunk) => input.push(chunk));
      socket.on('end', () => socket.end(frame(1, Buffer.concat(input))));
    } else {
      const data = options.output || (start.Tty ? Buffer.from('tty output\n')
        : Buffer.concat([frame(1, 'stdout\n'), frame(2, 'stderr\n')]));
      // ヘッダーとペイロードを途中で分割する。
      socket.write(data.subarray(0, 3));
      setImmediate(() => socket.end(data.subarray(3)));
    }
  });
  await new Promise((resolve) => server.listen(socketPath, resolve));
  t.after(async () => {
    for (const socket of sockets) socket.destroy();
    await new Promise((resolve) => server.close(resolve));
    await fs.rm(dir, { recursive: true, force: true });
  });
  const run = async (args = [missing], config = {}) => {
    const quote = (value) => `'${value.replaceAll("'", "'\\''")}'`;
    const binary = config.tty ? 'script' : (config.bash ? 'bash' : client);
    const command = config.tty ? ['-q', '-e', '-c', [client, ...args].map(quote).join(' '), '/dev/null']
      : (config.bash ? ['--noprofile', '--norc', '-c', config.bash] : args);
    const child = spawn(binary, command, {
        cwd: dir,
        env: { ...process.env, BASH_ENV: '', PATH: `${dir}:${path.dirname(client)}:${process.env.PATH}`,
          DOCKER_HOST: `unix://${socketPath}`,
          DOCKER_PROXY_CONTAINERS: containers.join('\n'), ...config.env },
        stdio: ['pipe', 'pipe', 'pipe'],
      });
    const stdout = [], stderr = [];
    child.stdout.on('data', (chunk) => stdout.push(chunk));
    if (config.signal) child.stdout.once('data', () => child.kill(config.signal));
    child.stderr.on('data', (chunk) => stderr.push(chunk));
    child.stdin.on('error', () => {});
    child.stdin.end(config.input || '');
    const [code, signal] = await once(child, 'close');
    assert.equal(signal, null);
    return { code, stdout: Buffer.concat(stdout).toString(), stderr: Buffer.concat(stderr).toString() };
  };
  return { run, calls, dir };
}

test('dp tries configured containers and preserves argv, cwd, streams and exit code', async (t) => {
  const { run, calls, dir } = await fixture(t, { containers: ['first', 'second', 'third'], absent: ['second', 'third'], exitCode: 7 });
  const args = [missing, 'argument with spaces', '', '$(touch injected)', '"quoted"'];
  const result = await run(args, { env: { DOCKER_PROXY_CONTAINERS: ' second \r third \r\n\n first ' } });
  assert.deepEqual(result, { code: 7, stdout: 'stdout\n', stderr: 'stderr\n' });
  const creates = calls.filter((c) => c.path.startsWith('/containers/') && c.path.endsWith('/exec'));
  assert.deepEqual(creates.map((c) => c.path), ['/containers/second/exec', '/containers/third/exec', '/containers/first/exec']);
  assert.deepEqual(creates[2].body, {
    Cmd: args, WorkingDir: dir, AttachStdin: true, AttachStdout: true, AttachStderr: true, Tty: false,
  });
  await assert.rejects(fs.stat(path.join(dir, 'injected')), { code: 'ENOENT' });
});

test('an explicit container overrides registration order and preserves remote arguments', async (t) => {
  for (const selector of [['--proxy-container-name', 'second'], ['--proxy-container-name=second'], ['-p', 'second'], ['-p=second']]) {
    await t.test(selector.join(' '), async (t) => {
      const { run, calls, dir } = await fixture(t, { exitCode: 7 });
      const args = ['dotnet', '--version', '--proxy-container-name', 'first', '-p', 'first', '-c', '/remote', '--cwd=/other', '--help', 'argument with spaces', '', '$(touch injected)'];
      const result = await run([...selector, ...args]);
      assert.deepEqual(result, { code: 7, stdout: 'stdout\n', stderr: 'stderr\n' });
      const creates = calls.filter((c) => c.path.endsWith('/exec'));
      assert.equal(creates.length, 1);
      assert.equal(creates[0].path, '/containers/second/exec');
      assert.deepEqual(creates[0].body, {
        Cmd: args, WorkingDir: dir, AttachStdin: true, AttachStdout: true, AttachStderr: true, Tty: false,
      });
      await assert.rejects(fs.stat(path.join(dir, 'injected')), { code: 'ENOENT' });
    });
  }
});

test('a missing executable in the selected container never falls back to another container', async (t) => {
  const { run, calls } = await fixture(t, { absent: ['first'] });
  const result = await run(['-p', 'first', missing]);
  assert.equal(result.code, 127);
  assert.match(result.stderr, /指定したコンテナ "first" にコマンド .* が見つかりません/);
  assert.deepEqual(calls.filter((c) => c.path.endsWith('/exec')).map((c) => c.path), ['/containers/first/exec']);
  assert.equal(calls.filter((c) => c.path.endsWith('/start')).length, 1);
});

test('a stopped selected container is reported without executing in a running container', async (t) => {
  const { run, calls } = await fixture(t);
  const result = await run(['-p', 'stopped', missing], {
    env: { DOCKER_PROXY_CONTAINERS: 'first\nstopped' },
  });
  assert.equal(result.code, 127);
  assert.match(result.stderr, /指定したコンテナ "stopped" が起動していません/);
  assert.equal(calls.filter((c) => c.path.endsWith('/exec')).length, 0);
});

test('an explicit container must exactly match a registered name even when it is running', async (t) => {
  const { run, calls } = await fixture(t, { containers: ['registered', 'unregistered'] });
  const result = await run(['-p', 'unregistered', missing], {
    env: { DOCKER_PROXY_CONTAINERS: 'registered' },
  });
  assert.equal(result.code, 126);
  assert.match(result.stderr, /コンテナ "unregistered" でのコマンド実行は許可されていません/);
  assert.match(result.stderr, /docker-proxy-containers=unregistered/);
  assert.equal(calls.filter((c) => c.path.endsWith('/exec')).length, 0);
});

test('explicit selection still enforces the proxy command allow-list', async (t) => {
  const { run, calls } = await fixture(t, { forbidden: true });
  const result = await run(['-p', 'second', missing]);
  assert.equal(result.code, 126);
  assert.match(result.stderr, /許可されていません。docker-proxy-allow/);
  assert.deepEqual(calls.filter((c) => c.path.endsWith('/exec')).map((c) => c.path), ['/containers/second/exec']);
  assert.equal(calls.filter((c) => c.path.endsWith('/start')).length, 0);
});

test('working directory options select a remote path without requiring it locally', async (t) => {
  const cases = [
    { options: ['-p', 'second', '-c', '/remote directory/$(touch injected)'], directory: '/remote directory/$(touch injected)' },
    { options: ['-c=/remote/work', '-p', 'second'], directory: '/remote/work' },
    { options: ['--proxy-container-name', 'second', '--cwd', '/remote/work'], directory: '/remote/work' },
    { options: ['--cwd=/remote/work', '-p', 'second'], directory: '/remote/work' },
    { options: ['-p', 'second', '-c', 'nested/../relative directory'], directory: 'relative directory' },
  ];
  for (const { options, directory } of cases) {
    await t.test(options.join(' '), async (t) => {
      const { run, calls, dir } = await fixture(t);
      const args = ['dotnet', 'test', '-c', 'Release'];
      const result = await run([...options, ...args]);
      assert.deepEqual(result, { code: 0, stdout: 'stdout\n', stderr: 'stderr\n' });
      const creates = calls.filter((c) => c.path.endsWith('/exec'));
      assert.equal(creates.length, 1);
      assert.equal(creates[0].path, '/containers/second/exec');
      assert.equal(creates[0].body.WorkingDir, path.resolve(dir, directory));
      assert.deepEqual(creates[0].body.Cmd, args);
      await assert.rejects(fs.stat(path.join(dir, 'injected')), { code: 'ENOENT' });
    });
  }
});

test('a working directory override is reused during automatic container selection', async (t) => {
  const { run, calls } = await fixture(t, { absent: ['first'] });
  const result = await run(['-c', '/remote/work', missing]);
  assert.equal(result.code, 0);
  const creates = calls.filter((c) => c.path.endsWith('/exec'));
  assert.deepEqual(creates.map((c) => c.path), ['/containers/first/exec', '/containers/second/exec']);
  assert.deepEqual(creates.map((c) => c.body.WorkingDir), ['/remote/work', '/remote/work']);
});

test('a missing remote working directory reports the Docker error without retrying', async (t) => {
  const { run, calls } = await fixture(t, { startError: 'chdir to cwd: no such file or directory' });
  const result = await run(['-p', 'second', '-c', '/missing/remote/directory', missing]);
  assert.equal(result.code, 125);
  assert.match(result.stderr, /chdir to cwd: no such file or directory/);
  assert.deepEqual(calls.filter((c) => c.path.endsWith('/exec')).map((c) => c.path), ['/containers/second/exec']);
  assert.equal(calls.filter((c) => c.path.endsWith('/start')).length, 1);
});

test('stdin is preserved after an absent executable and EOF reaches the remote command', async (t) => {
  const { run } = await fixture(t, { absent: ['first'], echoInput: true });
  const input = '入力\n'.repeat(100000);
  const result = await run([missing], { input });
  assert.equal(result.code, 0);
  assert.equal(result.stdout, input);
  assert.equal(result.stderr, '');
});

test('HTTP 200 raw-stream response also preserves stdin and stdout', async (t) => {
  const { run } = await fixture(t, { http200: true, echoInput: true });
  const result = await run([missing], { input: 'http200 input\n' });
  assert.deepEqual(result, { code: 0, stdout: 'http200 input\n', stderr: '' });
});

test('interactive terminal requests TTY and reads unframed output', {
  skip: spawnSync('script', ['--version']).status !== 0,
}, async (t) => {
  const { run, calls } = await fixture(t, { exitCode: 3 });
  const result = await run([missing], { tty: true });
  assert.equal(result.code, 3);
  assert.match(result.stdout, /tty output/);
  assert.equal(result.stderr, '');
  assert.equal(calls.find((c) => c.path.endsWith('/exec')).body.Tty, true);
  assert.equal(calls.find((c) => c.path.endsWith('/start')).body.Tty, true);
});

test('executed command exit code 127 never triggers a second execution', async (t) => {
  const { run, calls } = await fixture(t, { exitCode: 127 });
  assert.equal((await run()).code, 127);
  assert.equal(calls.filter((c) => c.path.endsWith('/start')).length, 1);
});

test('errors after command execution never trigger a second execution', async (t) => {
  const { run, calls } = await fixture(t, { inspectError: 'executable file not found in $PATH' });
  assert.equal((await run()).code, 125);
  assert.equal(calls.filter((c) => c.path.endsWith('/start')).length, 1);
});

test('SIGINT and SIGTERM stop streaming with the conventional exit code', async (t) => {
  const { run, calls } = await fixture(t, { waitForSignal: true });
  for (const [signal, code] of [['SIGINT', 130], ['SIGTERM', 143]]) {
    const result = await run([missing], { signal });
    assert.deepEqual(result, { code, stdout: 'ready\n', stderr: '' });
  }
  assert.equal(calls.filter((c) => c.path.endsWith('/json') && !c.path.startsWith('/containers')).length, 0);
});

test('allow-list denial is reported without starting or retrying the command', async (t) => {
  const { run, calls } = await fixture(t, { forbidden: true });
  const result = await run();
  assert.equal(result.code, 126);
  assert.match(result.stderr, /許可されていません。docker-proxy-allow/);
  assert.equal(calls.filter((c) => c.path.endsWith('/exec')).length, 1);
  assert.equal(calls.filter((c) => c.path.endsWith('/start')).length, 0);
});

test('a missing working directory stops execution rather than trying another container', async (t) => {
  const { run, calls } = await fixture(t, { startError: 'chdir to cwd: no such file or directory' });
  const result = await run();
  assert.equal(result.code, 125);
  assert.match(result.stderr, /Docker プロキシでエラーが発生しました/);
  assert.match(result.stderr, /chdir to cwd: no such file or directory/);
  assert.equal(calls.filter((c) => c.path.endsWith('/start')).length, 1);
});

test('all absent executables return 127', async (t) => {
  const { run } = await fixture(t, { absent: ['first', 'second'] });
  const result = await run();
  assert.equal(result.code, 127);
  assert.match(result.stderr, /コマンド .* が見つかりません/);
});

test('an empty allowed container list reports the required setting without creating an exec', async (t) => {
  const { run, calls } = await fixture(t);
  const result = await run([missing], { env: { DOCKER_PROXY_CONTAINERS: '' } });
  assert.equal(result.code, 125);
  assert.match(result.stderr, /docker-proxy-containers/);
  assert.equal(calls.length, 1);
});

test('unregistered visible containers are never tried by dp', async (t) => {
  const { run, calls } = await fixture(t, { containers: ['unregistered', 'registered'], absent: ['registered'] });
  const result = await run([missing], { env: { DOCKER_PROXY_CONTAINERS: 'registered\nstopped' } });
  assert.equal(result.code, 127);
  assert.deepEqual(calls.filter((c) => c.path.endsWith('/exec')).map((c) => c.path), ['/containers/registered/exec']);
});

test('disconnected proxy returns an actionable error', async (t) => {
  const { run, dir } = await fixture(t);
  const result = await run([missing], { env: { DOCKER_HOST: `unix://${dir}/missing.sock` } });
  assert.equal(result.code, 125);
  assert.match(result.stderr, /Docker プロキシに接続できませんでした/);
  assert.match(result.stderr, /no such file or directory/);
});

test('Bash does not forward commands without dp', async (t) => {
  const { run, calls } = await fixture(t);
  const local = await run([], { bash: 'printf local' });
  assert.deepEqual(local, { code: 0, stdout: 'local', stderr: '' });
  const absent = await run([], { bash: missing });
  assert.equal(absent.code, 127);
  assert.equal(calls.length, 0);
});

test('dp npx playwright --version runs remotely even when npx exists locally', async (t) => {
  const { run, dir, calls } = await fixture(t, { exitCode: 9 });
  await fs.writeFile(path.join(dir, 'npx'), '#!/bin/sh\nprintf local-npx', { mode: 0o755 });
  assert.equal((await run([], { bash: 'npx playwright --version' })).stdout, 'local-npx');
  assert.equal(calls.length, 0);
  const result = await run([], { bash: 'dp npx playwright --version' });
  assert.deepEqual(result, { code: 9, stdout: 'stdout\n', stderr: 'stderr\n' });
  assert.deepEqual(calls.find((c) => c.path.endsWith('/exec')).body.Cmd, ['npx', 'playwright', '--version']);
});

test('dp forwards explicit executable paths without consulting the local filesystem', async (t) => {
  const { run, calls } = await fixture(t);
  for (const command of ['/opt/tools/npx', './node_modules/.bin/playwright']) {
    assert.equal((await run([command, '--version'])).code, 0);
    assert.deepEqual(calls.filter((c) => c.path.endsWith('/exec')).at(-1).body.Cmd, [command, '--version']);
  }
});

test('dp runs without Node.js or any other program on PATH', async (t) => {
  const { run } = await fixture(t);
  const result = await run(['npx', 'playwright', '--version'], { env: { PATH: '/nonexistent' } });
  assert.deepEqual(result, { code: 0, stdout: 'stdout\n', stderr: 'stderr\n' });
});

test('a disabled or non-Unix proxy reports configuration guidance without executing locally', async (t) => {
  const { run, calls } = await fixture(t);
  for (const host of ['', 'tcp://localhost:2375']) {
    const result = await run(['node', '--version'], { env: { DOCKER_HOST: host } });
    assert.equal(result.code, 125);
    assert.match(result.stderr, /dp:.*docker-proxy-allow/);
    assert.equal(result.stdout, '');
  }
  assert.equal(calls.length, 0);
});

test('stopped registered containers are reported without creating an exec', async (t) => {
  const { run, calls } = await fixture(t);
  const result = await run([missing], { env: { DOCKER_PROXY_CONTAINERS: 'stopped' } });
  assert.equal(result.code, 127);
  assert.match(result.stderr, /登録済みのコンテナが起動していません/);
  assert.equal(calls.length, 1);
});

test('usage and help work without a proxy', async (t) => {
  const { run, calls } = await fixture(t);
  const usage = await run([], { env: { DOCKER_HOST: '' } });
  assert.equal(usage.code, 2);
  assert.match(usage.stderr, /使い方: dp \[-p コンテナ名\] \[-c ディレクトリ\] コマンド/);
  const help = await run(['--help'], { env: { DOCKER_HOST: '' } });
  assert.equal(help.code, 0);
  assert.match(help.stdout, /dp npx playwright --version/);
  assert.match(help.stdout, /dp --proxy-container-name workdir-dotnet-1 dotnet --version/);
  assert.match(help.stdout, /-p, --proxy-container-name/);
  assert.match(help.stdout, /-c, --cwd/);
  assert.match(help.stdout, /dp -p workdir-dotnet-1 -c \/path\/to\/current-directory dotnet --version/);
  assert.equal(calls.length, 0);
});

test('invalid selectors and missing commands report usage without contacting the proxy', async (t) => {
  const { run, calls } = await fixture(t);
  for (const args of [
    ['--proxy-container-name'],
    ['--proxy-container-name='],
    ['--proxy-container-name', ' ', missing],
    ['--proxy-container-name', 'second'],
    ['-p'],
    ['-p='],
    ['-p', ' ', missing],
    ['-p', 'second'],
    ['-c'],
    ['-c=', missing],
    ['-c', '/remote/work'],
    ['--cwd'],
    ['--cwd=', missing],
    ['-p', 'second', '-c', '/remote/work'],
    ['--unknown-option', missing],
  ]) {
    const result = await run(args, { env: { DOCKER_HOST: '' } });
    assert.equal(result.code, 2, JSON.stringify(args));
    assert.equal(result.stdout, '');
    assert.match(result.stderr, /使い方: dp/);
  }
  assert.equal(calls.length, 0);
});

test('truncated output is an error and never executes on a second container', async (t) => {
  const { run, calls } = await fixture(t, { output: frame(1, 'payload').subarray(0, 10) });
  const result = await run();
  assert.equal(result.code, 125);
  assert.match(result.stderr, /途中で途切れました/);
  assert.equal(calls.filter((c) => c.path.endsWith('/start')).length, 1);
});
