"""Build named fixture states through public consumer routes."""
import copy
import datetime as dt
import json
import uuid
from pathlib import Path
import assertions as checks

FIXTURES = Path(__file__).resolve().parent / 'fixtures'
NAMES = {'empty', 'three-day-week', 'adult-current-goals', 'adult-complete-basis', 'day-with-32-items',
         'one-food', 'twins', 'five-foods', 'unknown-nutrient', 'workout-and-weight', 'minor', 'pinned-food'}


def target(metric, value, kind='floor', period='day'):
    return {'metric': metric, 'period': period, 'kind': kind, 'value': {'abs': value}}


def owner_goals():
    return json.loads((FIXTURES / 'owner-goals.json').read_text())


def food(name, grams, kcal, protein=0, carbs=0, fat=0, fiber=0):
    return {'item': name, 'kind': 'food', 'portion_g': grams, 'kcal': kcal,
            'protein_g': protein, 'carbs_g': carbs, 'net_carbs_g': carbs,
            'fat_g': fat, 'sat_fat_g': 0, 'fiber_g': fiber}


def incident_items():
    return json.loads((FIXTURES / 'incident-items.json').read_text())['items']


def put_goals(api, doc):
    revision = api('GET', '/fuel/goals')['revision']
    return api('PUT', '/fuel/goals', {'goals': doc, 'base_revision': revision})


def add_items(api, items, clock, day='today', hour=None):
    body = {'client_id': str(uuid.uuid4()), 'local_time': clock.local_time(),
            'day': clock.dates[day], 'items': items, 'new': True}
    if hour:
        body['time'] = hour
    return api('POST', '/fuel/items', body)


def seed(name, api, clock):
    if name not in NAMES:
        raise ValueError('unknown seed: ' + name)
    if name == 'three-day-week':
        if clock.today.weekday() < 2:
            raise checks.EvidenceError('three-day week fixture requires Wednesday or later')
        for day, kcal in [('today', 150), ('yesterday', 270), ('day_minus_2', 390)]:
            add_items(api, [food('Week food '+day, 100, kcal)], clock, day=day, hour='12:00')
    if name in ('adult-current-goals', 'adult-complete-basis'):
        doc = owner_goals()
        doc['tz'] = clock.zone_name
        if name == 'adult-complete-basis':
            doc['profile'] = {'sex': 'male', 'birth_year': clock.today.year-35,
                              'height_cm': 178, 'weight_kg': 75, 'reference_weight_kg': 75}
        put_goals(api, doc)
    if name == 'day-with-32-items':
        put_goals(api, {'schema': 'fuel.goals/1', 'tz': clock.zone_name})
        rows = incident_items()
        add_items(api, rows[:1], clock, hour='12:00')
        for index in range(1, len(rows), 5):
            add_items(api, rows[index:index+5], clock, hour='19:%02d' % index)
    if name in ('one-food', 'pinned-food', 'workout-and-weight'):
        add_items(api, [food('Skyr', 250, 150, 27.5, 10, 0.5)], clock, hour='12:00')
    if name == 'twins':
        for hour in ('10:00', '12:00'):
            add_items(api, [food('Banana', 100, 89, 1.1, 20.2, 0.3, 2.6)], clock, hour=hour)
    if name == 'five-foods':
        add_items(api, [food(n, 100, 100) for n in ('Rice', 'Beans', 'Tomato', 'Chicken', 'Carrot')], clock)
    if name == 'unknown-nutrient':
        item = food('Mystery soup', 200, 100, 5, 10, 4)
        item['fiber_g'] = None
        add_items(api, [item], clock)
    if name == 'workout-and-weight':
        api('POST', '/fuel/weights', {'client_id': str(uuid.uuid4()), 'date': clock.dates['today'], 'kg': 75, 'source': 'api'})
        api('POST', '/fuel/workouts', {'client_id': str(uuid.uuid4()), 'date': clock.dates['today'],
                                      'label': 'Strength', 'kcal': 250, 'minutes': 45, 'source': 'api'})
    if name == 'minor':
        put_goals(api, {'schema': 'fuel.goals/1', 'tz': clock.zone_name,
                       'profile': {'birth_year': clock.today.year-16}, 'targets': [target('protein_g', 100)]})
    if name == 'pinned-food':
        buttons = api('GET', '/fuel/buttons')
        candidates = buttons['suggested']
        if not candidates:
            raise ValueError('seed pinned-food: no suggested button for seeded Skyr')
        api('PUT', '/fuel/buttons/' + candidates[0]['key'], {'pin_rank': 0, 'scale': 1, 'label': 'Skyr'})


def verify(name, state):
    counts = {'three-day-week': 1, 'empty': 0, 'adult-current-goals': 0, 'adult-complete-basis': 0,
              'day-with-32-items': 32, 'one-food': 1, 'pinned-food': 1,
              'workout-and-weight': 1, 'twins': 2, 'five-foods': 5, 'unknown-nutrient': 1, 'minor': 0}
    checks.require(len(state['days']['today']['items']) == counts[name], 'seed ' + name + ': wrong item count')
    if name == 'three-day-week':
        checks.require(all(len(state['days'][d]['items']) == 1 for d in ('today','yesterday','day_minus_2')), 'three-day week fixture incomplete')
        return
    checks.require(all(not day['items'] for key, day in state['days'].items() if key != 'today'),
                   'seed ' + name + ': unexpected food outside today')
    if name == 'day-with-32-items':
        for wanted in incident_items():
            matches = [item for item in state['days']['today']['items'] if item['item'] == wanted['item']]
            checks.require(len(matches) == 1, 'seed missing food: ' + wanted['item'])
            checks.require(matches[0]['portion_g'] == wanted['portion_g'], 'seed portion differs')
            for metric in ('kcal', 'protein_g', 'carbs_g', 'fat_g', 'fiber_g'):
                checks.require(matches[0]['macros'][metric] == wanted[metric], 'seed nutrient differs: ' + metric)
    if name in ('adult-current-goals', 'adult-complete-basis'):
        checks.targets(state['goals']['goals'], owner_goals()['targets'])
    if name == 'workout-and-weight':
        checks.require(len(state['weights']) == len(state['workouts']) == 1, 'workout or weight seed missing')
