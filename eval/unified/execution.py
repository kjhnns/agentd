"""Receipt-based execution, origin, and quota checks."""
import datetime as dt
import json
import re
import unicodedata
import assertions as checks

STRUCTURAL = {'schema', 'ref_syntax', 'ref_unknown', 'ref_unavailable', 'numeric_literal', 'photo_required', 'invalid_operation'}
FAILURE = 'I could not safely process that reply. Please send your request again.'
TIMEOUT = 'That took too long, so nothing was changed. Try again with a smaller request.'


def configured_limits(config):
    def seconds(value):
        units = {'h': 3600, 'm': 60, 's': 1, 'ms': .001, 'us': .000001, 'µs': .000001, 'ns': .000000001}
        parts = re.findall(r'(\d+(?:\.\d+)?)(ns|us|µs|ms|s|m|h)', value)
        checks.require(parts and ''.join(n+u for n,u in parts) == value, 'unsupported duration: '+value)
        result = sum(float(n)*units[u] for n,u in parts)
        checks.require(result > 0, 'duration must be positive')
        return result
    model = seconds(config.get('model_timeout', '60s'))
    codex = seconds(config['codex_call_timeout']) if config.get('codex_call_timeout') else float('inf')
    return {'job': min(90, seconds(config.get('log_budget', '90s'))),
            'text': min(45, model, codex), 'photo': min(60, model, codex)}


def repair(execution):
    execution = execution or {}
    r = execution.get('repair') or {}
    calls = execution.get('calls', [])
    return {'verified': len(calls) == 2 and calls[1].get('kind') == 'repair' and r.get('attempted') is True
            and bool(r.get('issues')) and all(i['code'] in STRUCTURAL for i in r['issues']),
            'attempted': r.get('attempted', False), 'status': r.get('status'), 'issues': r.get('issues', []),
            'basis': 'C10 execution.calls and execution.repair'}


def template(text):
    if text is None:
        return
    remainder = re.sub(r'\{[a-z][a-z0-9_]*(?:\.[a-z0-9_]+)+\}', '', text)
    checks.require('{' not in remainder and '}' not in remainder, 'invalid reference syntax in retained branch')
    checks.require(not any(unicodedata.category(c) in ('Nd', 'Nl', 'No') for c in remainder), 'literal numeral in retained model branch')


def judge(record, turn, before, after, fallbacks, history):
    receipt = record.get('artifacts', {}).get('receipt') or {}
    unified = 'unified_chat_v1' in before.get('account', {}).get('features', [])
    entry = record['entry']
    action = turn.get('action')
    natural = 'send' in turn
    admitted = natural or action in ('accept_proposal','accept_confirm','refuse_confirm','button_log','revert','replay')
    if admitted and receipt.get('schema') != 'fuel.turn.receipt/2':
        raise checks.EvidenceError('C10 receipt execution and reply origin missing', 'incomplete' if unified else 'unverified')
    if not admitted:
        quota_delta(before, after, 0, 0)
        checks.require(record['transport_attempts'] == record['model_calls'] == 0, 'zero-call action attempted transport')
        return
    for side, view in (('before', before), ('after', after)):
        if action != 'replay':
            goal_state = receipt.get('goals', {}).get(side)
            if goal_state is None:
                raise checks.EvidenceError('receipt goal revisions missing')
            checks.require(goal_state['revision'] == view['goals']['revision'], 'receipt goals revision differs from API state')
            if goal_state.get('document') is not None:
                checks.require(goal_state['document'] == view['goals']['goals'], 'receipt goals document differs from API state')
    execution = receipt.get('execution')
    if not execution or 'calls' not in execution or 'reply' not in receipt:
        raise checks.EvidenceError('receipt execution.calls or reply evidence missing')
    record['execution'] = execution
    calls = execution['calls']
    limits = {'job': 90, 'text': 45, 'photo': 60}
    limits.update(record.get('execution_limits') or {})
    allowance = limits['photo' if turn.get('send', {}).get('photos') else 'text']
    checks.require(execution['attempts'] == len(calls), 'receipt call count differs')
    actual = 0 if action == 'replay' else len(calls)
    checks.require(actual == record['model_calls'] == record['transport_attempts'], 'wrapper, receipt and journal calls disagree')
    checks.require(actual <= turn['expect'].get('model_calls', 2) and actual <= 2, 'transport call budget exceeded')
    r = repair(execution)
    record['repair'] = r
    record['repaired'] = actual == 2 and r['attempted']
    if len(calls) == 2:
        checks.require(r['verified'], 'second call lacks permitted structural repair evidence')
        start = dt.datetime.fromisoformat(calls[1]['started_at'].replace('Z', '+00:00'))
        admitted_at = dt.datetime.fromisoformat(receipt['admitted_at'].replace('Z', '+00:00'))
        checks.require(calls[1]['timeout_ms'] == allowance*1000, 'repair did not receive the full call allowance')
        checks.require((start-admitted_at).total_seconds()+allowance+5 <= limits['job']+.001, 'repair started outside remaining budget')
    if r['attempted']:
        checks.require(len(calls) == 2 and r['verified'], 'repair accounting disagrees with calls')
    if len(calls) == 1:
        checks.require(not r['attempted'] and r['status'] in ('not_needed','skipped_budget'), 'unexplained repair status')
    if natural:
        elapsed = (dt.datetime.fromisoformat(receipt['completed_at'].replace('Z','+00:00')) - dt.datetime.fromisoformat(receipt['admitted_at'].replace('Z','+00:00'))).total_seconds()
        checks.require(elapsed <= limits['job']+.5, 'turn exceeded C10 job deadline')
    for i, c in enumerate(calls):
        checks.require(c['index'] == i+1 and c['kind'] == ('initial' if i == 0 else 'repair'), 'invalid transport call sequence')
        checks.require(c['timeout_ms'] <= allowance*1000, 'call exceeds C10 allowance')
        started = dt.datetime.fromisoformat(c['started_at'].replace('Z', '+00:00'))
        admitted_at = dt.datetime.fromisoformat(receipt['admitted_at'].replace('Z', '+00:00'))
        checks.require(0 <= (started-admitted_at).total_seconds() and
                       (started-admitted_at).total_seconds()+c['timeout_ms']/1000+5 <= limits['job']+.001,
                       'call deadline exceeds reserved commit budget')
    reply = receipt['reply']
    if 'origin' not in reply or 'selected_key' not in reply:
        raise checks.EvidenceError('reply origin or selected key missing')
    checks.require(reply['origin'] in ('model','interface'), 'invalid reply origin')
    request = record.get('request')
    if request and request[2] is not None:
        body = request[2]
        for field in ('text','local_time','mode','proposal_id','proposal_action','confirm','intent','intent_hint'):
            expected = body.get(field, '' if field == 'text' else None)
            if field in ('text','local_time') and expected is not None:
                expected = expected.strip()
            checks.require(receipt['input'][field] == expected, 'receipt input differs from request: '+field)
    issues = execution.get('issues')
    if issues is None:
        raise checks.EvidenceError('execution issues missing')
    for issue in issues:
        checks.require(issue['code'] == 'branch_dropped' and issue['field'] in ('/reply/fail','/reply/restricted','/reply/adjusted'), 'dropped selected reply part')
        if len(calls) == 1 and reply.get('branches'):
            checks.require(reply['branches'][issue['field'].split('/')[-1]] is None, 'dropped branch retained')
    for value in (reply.get('branches') or {}).values():
        template(value)
    for op in receipt.get('normalized_operations', []):
        if op['kind'] == 'ask':
            for choice in op['payload']['choices']:
                template(choice['label'])
            if op['payload']['purpose'] == 'no_food':
                checks.require(bool(turn.get('send', {}).get('photos')), 'photo-only no_food on text turn')
    quota_delta(before, after, int(natural and action != 'replay'), int(bool(turn.get('send', {}).get('photos')) and action != 'replay'))
    quota = receipt.get('quota')
    if quota is None:
        raise checks.EvidenceError('quota receipt missing')
    if action != 'replay':
        checks.require(quota['turns'] == int(natural) and quota['photos'] == int(bool(turn.get('send', {}).get('photos'))), 'wrong quota charge')
    else:
        checks.require(checks.domain_state(before, 'account') == checks.domain_state(after, 'account'), 'replay changed account')
        checks.require(before['account'].get('quota') == after['account'].get('quota'), 'replay charged quota')
    expected_labels = {f'/normalized_operations/{i}/payload/choices/{j}/label': c['label'] for i, op in enumerate(receipt.get('normalized_operations', [])) if op['kind'] == 'ask' for j,c in enumerate(op['payload']['choices'])}
    displays = receipt.get('display_fields', [])
    checks.require(len(displays) == len(expected_labels) and {d['field'] for d in displays} == set(expected_labels), 'ask display evidence missing or duplicated')
    for display in displays:
        verify_rendering(expected_labels[display['field']], display['text'], display['reply_provenance'])
        checks.check_numbers(display['text'], {'reply_provenance':display['reply_provenance']}, after, {}, before, {'receipt':receipt})
    size = len(json.dumps(receipt, ensure_ascii=False, separators=(',', ':')).encode())
    record['receipt_bytes'] = size
    checks.require(size <= 256*1024, 'receipt exceeds 256 KiB')
    additions = [c for c in receipt.get('food', {}).get('changes', []) if c['kind'] == 'add']
    if 0 < len(additions) <= 3:
        checks.require(size < 8192, 'small food receipt exceeds 8 KiB')
    if turn['expect'].get('timeout'):
        checks.require(reply['origin'] == 'interface' and reply['selected_key'] is None and reply['text'] == TIMEOUT, 'timeout is not truthful fixed interface sentence')
        checks.require(len(calls) == 1 and calls[0]['outcome'] == 'timeout' and not r['attempted'], 'timeout caused repair')
    elif turn['expect'].get('repair_issue'):
        checks.require(r['verified'] and turn['expect']['repair_issue'] in [i['code'] for i in r['issues']], 'required repair issue missing')
        checks.require((reply['origin'] == 'model' and reply['selected_key'] == 'ok' and r['status'] == 'succeeded') or
                       (reply['origin'] == 'interface' and reply['text'] == FAILURE and r['status'] == 'failed'), 'wrong repair result')
        state = record.get('pre_repair_state')
        if state is None:
            raise checks.EvidenceError('state before repair transport missing')
        checks.require(checks.food_state(state) == checks.food_state(before), 'food written before repair')
        for k in ('goals', 'metadata', 'buttons', 'plans', 'weights', 'workouts'):
            checks.require(checks.domain_state(state, k) == checks.domain_state(before, k), k + ' written before repair')
    elif natural:
        outcome = receipt['outcome']
        if outcome == 'awaiting_confirmation':
            checks.require(turn['expect'].get('confirm') and reply['origin'] == 'interface' and not reply['text'],
                           'scenario did not request a confirmation-only reply')
        elif reply['origin'] != 'interface':
            refusal = outcome in turn['expect'].get('interface_outcomes', [])
            minor = outcome == 'restricted' and turn['expect'].get('reply', {}).get('allow_minor')
            checks.require(outcome in ('ok','adjusted') or refusal or minor, 'scenario requires a successful model outcome')
            expected_keys = ('ok','adjusted') if outcome == 'adjusted' else ('restricted',) if minor or outcome == 'restricted' else ('fail',) if refusal else ('ok',)
            checks.require(reply['origin'] == 'model' and reply['selected_key'] in expected_keys, 'unsuccessful selected reply branch')
    if reply['origin'] == 'interface':
        if natural:
            expected = turn['expect']
            permitted = receipt['outcome'] in expected.get('interface_outcomes', []) or (
                receipt['outcome'] == 'awaiting_confirmation' and expected.get('confirm')) or (
                receipt['outcome'] == 'restricted' and expected.get('reply', {}).get('allow_minor')) or (
                receipt['outcome'] == 'failed' and (expected.get('timeout') or expected.get('repair_issue')))
            checks.require(permitted, 'scenario requires a successful model-origin answer')
        interface_reply(receipt, turn, fallbacks, before=before, after=after)
    if action == 'accept_confirm' and receipt['outcome'] in ('ok','adjusted'):
        checks.require(reply['origin'] == 'model' and reply['selected_key'] == 'ok', 'confirmation lost the frozen model reply')
    if reply['origin'] == 'model':
        checks.require(bool(calls) or action == 'accept_confirm', 'model reply without transport or deferred confirmation')
        checks.require(not calls or calls[-1]['outcome'] == 'ok', 'model reply from failed transport')
        checks.require(len(calls) != 2 or r['status'] == 'succeeded', 'model reply from failed repair')
        if action not in ('accept_confirm','replay'):
            checks.require(reply['source_turn_id'] == receipt['turn_id'], 'model reply names another source turn')
        elif action == 'accept_confirm':
            previous = history.get(turn.get('from'), {})
            source = previous.get('entry', {}).get('turn_id')
            checks.require(source is not None and reply['source_turn_id'] == source, 'deferred reply names another source turn')
            pending = (previous.get('artifacts', {}).get('receipt') or {}).get('pending')
            if pending is None:
                raise checks.EvidenceError('frozen pending reply evidence missing')
            checks.require(reply.get('branches') == pending['reply'], 'confirmation rewrote frozen reply branches')
        selected = (reply.get('branches') or {}).get(reply['selected_key'])
        checks.require(isinstance(selected, str), 'selected reply branch absent')
        verify_rendering(selected, reply['text'], receipt.get('reply_provenance', []))
    if reply['origin'] == 'model' and action != 'replay':
        checks.check_numbers(reply['text'], {'reply_provenance':receipt.get('reply_provenance')}, after, {}, before, {'receipt':receipt})
    if entry.get('reply'):
        suppressed = entry['reply'].get('origin') == 'interface' and entry['reply'].get('text') == fallbacks.get('minor') and action == 'replay'
        if not suppressed:
            checks.require(entry['reply'] == {k: reply[k] for k in ('text','origin')}, 'public reply differs from receipt')
            checks.require(entry.get('reply_provenance') == receipt.get('reply_provenance'), 'public provenance differs from receipt')


def interface_reply(receipt, turn, fallbacks, *, before=None, after=None):
    reply = receipt['reply']
    checks.require(reply['selected_key'] is None and not receipt.get('reply_provenance') and reply.get('source_turn_id') is None,
                   'interface reply has model provenance')
    text, outcome = reply['text'], receipt['outcome']
    issues = {i['code'] for i in receipt.get('issues', [])}
    calls = receipt['execution']['calls']
    transport = calls[-1]['outcome'] if calls else None
    r = receipt['execution']['repair']
    allowed = False
    if turn.get('action') == 'revert' and outcome == 'ok':
        checks.require(not calls and receipt['quota'] == dict(receipt['quota'], turns=0, photos=0), 'revert charged a model call or quota')
        checks.require(before is not None and after is not None and
                       checks.food_state(before) != checks.food_state(after) and receipt['food']['changes'],
                       'revert success has no committed food effects')
        checks.provenance.validate_receipt_state(before, after, receipt)
        allowed = bool(text.strip())
    elif not text:
        allowed = outcome == 'awaiting_confirmation' or turn.get('action') in ('accept_proposal','accept_confirm','button_log','replay')
    elif text == FAILURE:
        allowed = outcome == 'failed' and (r['status'] in ('failed','skipped_budget') or 'context_limit' in issues)
    elif text == 'I could not make that change. Nothing was changed.':
        allowed = outcome in ('refused','failed') and not (reply.get('branches') or {}).get('fail')
    elif text == fallbacks.get('minor'):
        allowed = outcome == 'restricted' and not (reply.get('branches') or {}).get('restricted')
    elif text in (TIMEOUT, 'That took too long. Your message was saved, but no change was made. Try again with a smaller request.'):
        saved = bool(receipt.get('safety', {}).get('evidence'))
        allowed = outcome == 'failed' and transport == 'timeout' and (text != TIMEOUT) == saved
    elif text == 'Fuel is busy right now. Nothing was logged. Please try again in a minute.':
        allowed = outcome == 'failed' and transport in ('rate_limited','unavailable')
    elif text == 'Cancelled. Nothing changed.':
        allowed = outcome == 'cancelled' and turn.get('action') == 'refuse_confirm'
    elif text == 'This confirmation is unavailable. Please send your request again.':
        allowed = 'confirmation_unavailable' in issues
    elif text == 'This proposal is no longer available.':
        allowed = 'proposal_unavailable' in issues
    elif text in ('Please confirm this change without a photo.', 'Please send the removal or move request as text without a photo.'):
        allowed = bool(receipt['input']['photo_ids']) and receipt['input']['confirm'] is not None
    checks.require(allowed, 'interface sentence does not match its C10 outcome')


def quota_delta(before, after, turns, photos):
    if before.get('usage') is None or after.get('usage') is None:
        raise checks.EvidenceError('independent quota counters missing')
    for key, delta in (('turns', turns), ('photos', photos)):
        checks.require(after['usage'][key]-before['usage'][key] == delta, 'independent quota charge differs: ' + key)


def verify_rendering(template_text, text, spans):
    refs = list(re.finditer(r'\{([a-z][a-z0-9_]*(?:\.[a-z0-9_]+)+)\}', template_text))
    checks.require(len(refs) == len(spans), 'dropped or invented reply reference')
    source_pos = rendered_pos = 0
    for ref, span in zip(refs, spans):
        checks.require(span['reference'] == ref.group(1), 'rendered reference order differs')
        checks.require(text[rendered_pos:span['start']] == template_text[source_pos:ref.start()], 'dropped or invented model reply part')
        source_pos, rendered_pos = ref.end(), span['end']
    checks.require(text[rendered_pos:] == template_text[source_pos:], 'dropped or invented model reply part')
