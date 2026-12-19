"""Exercise organization contracts on the job's fresh loopback databases."""
import json
import os
import re
import subprocess
import sys
import tempfile
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
from database_gate import redact_output, validate_environment, validate_organization_events

ROUTES = (
    'PersonalCompatibility', 'RateLimitContract',
    'CreationIdempotency', 'CreationRatePolicy', 'CountPolicy', 'NameUniqueness', 'SelectionProductionRoutes',
    'LifecycleWriteReceipts', 'LifecycleInvitationConflicts', 'LifecycleInvitationIdentity',
    'LifecycleProofBindingsAndExpiry', 'MemberRemoveP2AHTTP', 'AuthorityTransitions',
    'CredentialScopeIntersection', 'TaskAccess', 'TaskFundingIsolation', 'TaskBatchRead',
    'TaskListRevocation', 'TaskReadLifecycle', 'WalletSync', 'BillingChat', 'SelfCharges',
    'WalletTask', 'WalletTaskFileSet', 'TaskExport', 'InvitationPresentation',
    'LifecycleConsumedProofAndAtomicRollback', 'LifecycleVisibilityAndRevision',
    'TaskSettlementHandoff', 'TaskReceiptRecovery', 'TaskFinalRejection', 'TaskRuntimeWiring',
)


def run(package, expression, env):
    result = subprocess.run(
        ['go', 'test', '-count=1', '-json', '-timeout=8m', './' + package, '-run', expression],
        env=env, capture_output=True, text=True, timeout=600,
    )
    events = [json.loads(line) for line in result.stdout.splitlines()]
    if result.returncode or any(event['Action'] in ('skip', 'fail') for event in events):
        for event in events:
            if event['Action'] in ('skip', 'fail'):
                print(event.get('Test', package), event['Action'])
        print(redact_output(result.stderr, env))
        raise ValueError('organization tests failed or skipped')
    return events


def trusted_personal_keys(directory, env):
    """Run the real Linux installer separately from the unprivileged HTTP test."""
    bundle = Path(directory).resolve() / 'personal'
    bundle.mkdir(mode=0o755)
    bundle.chmod(0o755)
    build = dict(env, CGO_ENABLED='0')
    subprocess.run(['go', 'build', '-o', str(bundle/'app'), '.'], env=build, check=True, timeout=360)
    subprocess.run(['go', 'test', '-c', '-o', str(bundle/'router.test'), './router'], env=build, check=True, timeout=300)
    # The fixture client only identifies the database provisioned in this container.
    client = bundle / 'client'
    client.write_text("""#!/bin/sh
[ "$(id -u)" != 0 ] && [ ! -w /run/birth.json ] || exit 9
echo '{"Engine":"sqlite","DSN":"/run/data/test.db","Journal":"/run/birth.json"}'
""")
    client.chmod(0o755)
    for name in ('app', 'router.test'):
        (bundle / name).chmod(0o755)
    setup = """
        mkdir /run/data || exit 21
        /fixture/app db-bootstrap fresh --engine sqlite --target /run/data/test.db --journal /run/birth.json || exit 22
        chown postgres /run/data /run/data/test.db
        export NEWAPI_BOOTSTRAP_CLIENT=/fixture/client NEWAPI_BOOTSTRAP_ENGINE=sqlite NEWAPI_TEST_PROFILE=isolated-ci
        drop=$(command -v gosu || command -v su-exec) || exit 23
        exec "$drop" postgres /fixture/router.test -test.v -test.timeout=90s -test.run '^TestOrganizationPersonalCompatibility$'
    """
    # Reuse the database job's existing image with no service volume or network.
    result = subprocess.run([
        'docker', 'run', '--rm', '--pull=never', '--network=none', '--read-only',
        '--cap-drop=ALL', '--cap-add=CHOWN', '--cap-add=SETUID', '--cap-add=SETGID',
        '--security-opt=no-new-privileges', '--tmpfs=/run:rw,nosuid,nodev,mode=0755',
        '--tmpfs=/tmp:rw,nosuid,nodev,mode=1777', '--mount', f'type=bind,src={bundle},dst=/fixture,readonly',
        '--entrypoint=/bin/sh', 'postgres:15-alpine', '-ec', setup,
    ], capture_output=True, text=True, timeout=150)
    if result.returncode or 'validated both trusted personal key batches' not in result.stdout or not re.search(
            r'^--- PASS: TestOrganizationPersonalCompatibility ', result.stdout, re.M):
        # Never emit token-bearing assertion payloads.
        lines = re.findall(r'organization_access_test.go:[0-9]+', result.stdout)
        raise ValueError(f'Trusted personal key test failed, exit={result.returncode}, locations={lines[-4:]}')
    print('Trusted personal key batches passed with Linux db-bootstrap and non-root service')


if __name__ == '__main__':
    env = os.environ.copy()
    validate_environment(env)
    env['NEWAPI_REQUIRE_DATABASES'] = '1'
    matrix = run('model', '^TestOrganizationLifecycleDatabaseMatrix$', env)
    for dialect in ('sqlite', 'mysql', 'postgres'):
        required = validate_organization_events(matrix, 0, dialect)
        for event in matrix:
            if event.get('Test', '').endswith('/' + dialect + '/billing') and 'owned temporary database' in event.get('Output', ''):
                print(redact_output(event['Output'], env).strip())
        print(dialect, len(required), 'required cases passed')
    local = {k: v for k, v in env.items() if not k.startswith(('TEST_', 'NEWAPI_'))}
    run("cmd/org-task-adapter", "^TestOrganizationTaskAuthority$", local)
    run('service', '^Test(OrganizationOAuthTurn|FirstPartyPermissionBoundary|OAuthPersonalRegistration)$', local)
    address = env.get('NEWAPI_CREATION_REDIS_ADDR', '')
    if not re.fullmatch(r'127\.0\.0\.1:[1-9][0-9]{0,4}', address):
        raise ValueError('Dedicated loopback Redis required')
    local['NEWAPI_CREATION_REDIS_ADDR'] = address
    local['NEWAPI_TEST_PROFILE'] = 'isolated-ci'
    with tempfile.TemporaryDirectory() as directory:
        trusted_personal_keys(directory, local)
        binary = str(Path(directory).resolve() / 'organization-app')
        subprocess.run(['go', 'build', '-o', binary, '.'], env=local, check=True, timeout=300)
        local['NEWAPI_ORGANIZATION_TASK_APP_BINARY'] = binary
        routes = run('router', '^TestOrganization(' + '|'.join(ROUTES) + ')$', local)
    passed = {event.get('Test') for event in routes if event['Action'] == 'pass'}
    missing = {'TestOrganization' + case for case in ROUTES} - passed
    if missing:
        raise ValueError(f'Missing organization contracts: {sorted(missing)}')
    print(len(ROUTES), 'organization HTTP contracts passed')
