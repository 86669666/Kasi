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
        binary = str(Path(directory).resolve() / 'organization-app')
        subprocess.run(['go', 'build', '-o', binary, '.'], env=local, check=True, timeout=300)
        local['NEWAPI_ORGANIZATION_TASK_APP_BINARY'] = binary
        routes = run('router', '^TestOrganization(' + '|'.join(ROUTES) + ')$', local)
    passed = {event.get('Test') for event in routes if event['Action'] == 'pass'}
    missing = {'TestOrganization' + case for case in ROUTES} - passed
    if missing:
        raise ValueError(f'Missing organization contracts: {sorted(missing)}')
    print(len(ROUTES), 'organization HTTP contracts passed')
