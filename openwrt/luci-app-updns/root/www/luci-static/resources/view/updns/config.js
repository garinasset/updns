'use strict';
'require view';
'require form';
'require rpc';
'require uci';
'require ui';
'require fs';
'require poll';
'require validation';

var callServiceList = rpc.declare({
	object: 'service',
	method: 'list',
	params: [ 'name' ],
	expect: {}
});

var callCacheSize = rpc.declare({
	object: 'file',
	method: 'read',
	params: [ 'path' ],
	expect: { data: '' }
});

var statusPollRegistered = false;
var domainListToggleRegistered = false;
var domainListStatusPollRegistered = false;
var domainListStatuses = {};
var originalUciMove;
var NO_MATCH = '__no_match__';

function parseLocalResolvers(content, configuredUpstreams) {
	var addresses = {};
	var resolvers = [];
	var index = 0;

	configuredUpstreams.forEach(function(upstream) {
		if (upstream.address)
			addresses[upstream.address] = true;
	});

	String(content || '').split(/\r?\n/).forEach(function(line) {
		var fields = line.trim().split(/\s+/);
		if (fields.length !== 2 || fields[0] !== 'nameserver' || addresses[fields[1]])
			return;

		addresses[fields[1]] = true;
		index++;
		resolvers.push({
			name: 'local-resolv-' + index,
			address: fields[1]
		});
	});

	return resolvers;
}

function addMultiValues(option, values) {
	values.forEach(function(item) {
		option.value(item.value, item.label);
	});
}

function addMultiValueOption(section, key, title, description, values) {
	var option = section.option(
		values.length ? form.MultiValue : form.DummyValue,
		key, title, description
	);

	if (values.length)
		addMultiValues(option, values);
	else
		option.default = _('No options available');

	return option;
}

function addDynamicMultiValueOption(section, key, title, description, getValues, refreshers) {
	var option = section.option(form.MultiValue, key, title, description);
	var placeholder = option.placeholder;
	var renderWidget = option.renderWidget;

	refreshers.push(function() {
		var values = getValues();
		option.keylist = [];
		option.vallist = [];
		addMultiValues(option, values);
		option.placeholder = values.length ? placeholder : _('No options available');
	});

	option.renderWidget = function() {
		if (!this.keylist || !this.keylist.length)
			return E('span', { 'class': 'cbi-value-description' }, _('No options available'));

		return renderWidget.apply(this, arguments);
	};

	return option;
}

function listDomainLists() {
	var lists = (uci.sections('updns', 'domainlist') || []).map(function(section) {
		var path = domainListPath(section);
		var name = section.name || section['.name'];
		return { value: name, label: name + ' (' + path + ')' };
	});

	lists.unshift({ value: NO_MATCH, label: _('Do Not Match (Fallback Rule)') });
	return lists;
}

function domainListPath(section) {
	return section.file || section.path || '';
}

function absoluteDomainListPath(path) {
	path = String(path || '');
	if (path && path.charAt(0) !== '/')
		path = '/etc/updns/domainlists/' + path;
	var parts = [];
	path.split('/').forEach(function(part) {
		if (!part || part === '.')
			return;
		if (part === '..')
			parts.pop();
		else
			parts.push(part);
	});
	return path ? '/' + parts.join('/') : '';
}

function domainListPathConflict(sectionID, path, remote) {
	path = absoluteDomainListPath(path);
	return (uci.sections('updns', 'domainlist') || []).some(function(section) {
		return section['.name'] !== sectionID && (remote || section.url) &&
			absoluteDomainListPath(domainListPath(section)) === path;
	});
}

function formatDomainListTime(value) {
	var date = new Date(value);
	return '%04d/%02d/%02d %02d:%02d:%02d'.format(
		date.getFullYear(), date.getMonth() + 1, date.getDate(),
		date.getHours(), date.getMinutes(), date.getSeconds());
}

function domainListStatusText(status) {
	if (status && status.updating)
		return _('Updating…');
	if (!status || !status.last_attempt)
		return '----/--/-- --:--:--';
	var date = formatDomainListTime(status.last_attempt);
	if (!status.error)
		return date;
	var text = _('Failed: %s').format(date) + '\n' + _('Reason: %s').format(status.error);
	if (status.last_success)
		text += '\n' + _('Last successful update: %s').format(formatDomainListTime(status.last_success));
	return text;
}

function refreshDomainListRows(root) {
	var section = root && root.querySelector('#cbi-updns-domainlist');
	if (!section)
		return;
	section.querySelectorAll('tr.cbi-section-table-row').forEach(function(row) {
		var id = row.getAttribute('data-sid');
		var name = uci.get('updns', id, 'name') || '';
		var remote = !!uci.get('updns', id, 'url');
		var cell = row.querySelector('[data-name="_status"]');
		if (cell) {
			var status = domainListStatuses[name];
			cell.style.whiteSpace = 'pre-line';
			cell.style.color = status && status.error && !status.updating ? '#b42318' : '';
			cell.removeAttribute('title');
			cell.textContent = domainListStatusText(status);
		}
		var actions = row.querySelector('.cbi-section-actions > div');
		if (!actions)
			return;
		actions.parentNode.style.minWidth = '220px';
		actions.parentNode.style.width = '220px';
		var button = actions.querySelector('.updns-list-update');
		if (!button) {
			button = E('button', {
				'type': 'button',
				'class': 'btn cbi-button cbi-button-action updns-list-update',
				'click': function(ev) {
					ev.preventDefault();
					button.disabled = true;
					return fs.exec('/usr/libexec/updns-domainlists', [ 'update', name ]).then(function(result) {
						if (result.code !== 0)
							throw new Error(result.stderr || _('Domain list update failed'));
						return updateDomainListStatuses(root);
					}).catch(function(error) {
						ui.addNotification(null, E('p', {}, [ String(error) ]), 'danger');
						return updateDomainListStatuses(root);
					}).finally(function() {
						button.disabled = !!(domainListStatuses[name] && domainListStatuses[name].updating);
					});
				}
			});
			actions.insertBefore(button, actions.querySelector('.cbi-button-edit'));
		}
		button.textContent = remote ? _('Update Now') : _('Re-read');
		button.disabled = !!(domainListStatuses[name] && domainListStatuses[name].updating);
	});
}

function updateDomainListStatuses(root) {
	return fs.exec('/usr/libexec/updns-domainlists', [ 'status' ]).then(function(result) {
		if (result.code !== 0)
			throw new Error(result.stderr || _('Domain list status unavailable'));
		var statuses = JSON.parse(result.stdout);
		domainListStatuses = {};
		statuses.forEach(function(status) { domainListStatuses[status.name] = status; });
		refreshDomainListRows(root);
	}).catch(function(error) {
		var section = root && root.querySelector('#cbi-updns-domainlist');
		if (section)
			section.querySelectorAll('[data-name="_status"]').forEach(function(cell) {
				cell.textContent = _('Unavailable');
				cell.style.color = '';
				cell.title = String(error);
			});
	});
}

function getDomainListValues(value) {
	if (Array.isArray(value))
		return value;

	return value ? [ value ] : [];
}

function listDomainListOwners(exceptSectionID) {
	var owners = {};

	(uci.sections('updns', 'rule') || []).forEach(function(rule) {
		if (rule['.name'] === exceptSectionID)
			return;

		var ruleName = rule.name || rule['.name'];
		if (isFallbackRule(rule))
			owners[NO_MATCH] = owners[NO_MATCH] || ruleName;
		getDomainListValues(rule.domain_lists).forEach(function(name) {
			owners[name] = owners[name] || ruleName;
		});
	});

	return owners;
}

function markUnavailableDomainLists(frame, sectionID) {
	var owners = listDomainListOwners(sectionID);

	frame.querySelectorAll('.cbi-dropdown li[data-value]').forEach(function(item) {
		var owner = owners[item.dataset.value];
		if (!owner)
			return;

		item.classList.add('updns-domain-list-unavailable');
		item.setAttribute('aria-disabled', 'true');
		item.style.opacity = '0.55';
		item.style.pointerEvents = 'none';
		item.title = _('Already used by rule: %s').format(owner);

		var checkbox = item.querySelector('input[type="checkbox"]');
		if (checkbox)
			checkbox.disabled = true;

		var label = item.querySelector('label');
		if (label)
			label.textContent += ' - ' + item.title;
	});
}

function isFallbackRule(rule) {
	return rule.domain_match === '0';
}

function moveFallbackRuleToLast() {
	var rules = uci.sections('updns', 'rule') || [];
	var fallback = rules.find(isFallbackRule);

	if (fallback && rules[rules.length - 1] !== fallback)
		originalUciMove.call(uci, 'updns', fallback['.name'],
			rules[rules.length - 1]['.name'], true);
}

function installRuleOrderGuard() {
	if (originalUciMove)
		return;

	originalUciMove = uci.move;
	uci.move = function(config) {
		var result = originalUciMove.apply(this, arguments);
		if (config === 'updns')
			moveFallbackRuleToLast();
		return result;
	};
}

function updateFallbackDragHandles(root) {
	if (!root)
		return;

	var section = root.querySelector('#cbi-updns-rule');
	if (!section)
		return;

	var rules = uci.sections('updns', 'rule') || [];
	var rows = Array.from(section.querySelectorAll('tbody tr')).filter(function(row) {
		return row.querySelector('.drag-handle');
	});

	rules.forEach(function(rule, index) {
		var handle = rows[index] && rows[index].querySelector('.drag-handle');
		if (!handle)
			return;

		handle.disabled = isFallbackRule(rule);
		handle.title = isFallbackRule(rule)
			? _('Fallback rules are always kept last.')
			: _('Drag to reorder');
	});
}

function isLocalAnswerAction(value) {
	return value === 'nxdomain' || value === 'zeroip';
}

function updateRuleActionFrames(modal) {
	if (!modal)
		return;

	var block = modal.querySelector('.cbi-value[data-name="block"] select');
	var blocked = !!block && block.value !== 'none';

	[ 'upstreams', 'ecs', 'ipv4_nftsets', 'ipv6_nftsets', 'add_upstream_ips', 'action' ].forEach(function(name) {
		var frame = modal.querySelector('.cbi-value[data-name="' + name + '"]');
		if (frame)
			frame.style.display = blocked ? 'none' : '';
	});
}

function getActiveRuleModal() {
	return Array.from(document.querySelectorAll('.modal')).find(function(frame) {
		return getComputedStyle(frame).visibility !== 'hidden' &&
			frame.querySelector('.cbi-value[data-name="action"] select');
	});
}

function isNXDomainSelected() {
	var modal = getActiveRuleModal();
	var block = modal && modal.querySelector('.cbi-value[data-name="block"] select');
	return !!block && block.value !== 'none';
}

function hideOptionForLocalAnswer(option) {
	var renderFrame = option.renderFrame;
	option.renderFrame = function(section_id, in_table) {
		var frame = renderFrame.apply(this, arguments);
		if (!in_table && isLocalAnswerAction(uci.get('updns', section_id, 'action')))
			frame.style.display = 'none';
		return frame;
	};
}

function hideAndClearOptionForNXDomain(option, key) {
	hideOptionForLocalAnswer(option);
	var write = option.write;
	option.write = function(section_id) {
		if (isNXDomainSelected()) {
			uci.unset('updns', section_id, key);
			return Promise.resolve();
		}

		return write ? write.apply(this, arguments) : Promise.resolve();
	};
}

function installDomainListToggle() {
	if (domainListToggleRegistered)
		return;

	document.addEventListener('change', function(event) {
		var widget = event.target;
		if (!widget.matches)
			return;

		var modal = widget.closest('.modal');
		if (!modal)
			return;

		if (widget.matches('.cbi-value[data-name="block"] select'))
			updateRuleActionFrames(modal);
	});
	document.addEventListener('cbi-dropdown-change', function(event) {
		var node = event.target;
		if (!node.closest || !node.closest('.cbi-value[data-name="domain_lists"]'))
			return;

		var frame = node.closest('.cbi-value[data-name="domain_lists"]');
		var instance = event.detail && event.detail.instance;
		if (!instance || instance.noMatchBusy)
			return;

		var values = getDomainListValues(instance.getValue());
		var hadNoMatch = frame.dataset.hadNoMatch === '1';
		var hasNoMatch = values.indexOf(NO_MATCH) !== -1;

		if (hasNoMatch && values.length > 1) {
			instance.noMatchBusy = true;
			values = hadNoMatch
				? values.filter(function(value) { return value !== NO_MATCH; })
				: [ NO_MATCH ];
			instance.setValue(values);
			instance.noMatchBusy = false;
			hasNoMatch = values.indexOf(NO_MATCH) !== -1;
		}

		frame.dataset.hadNoMatch = hasNoMatch ? '1' : '0';
	});
	document.addEventListener('reset', function(event) {
		var modal = event.target.closest && event.target.closest('.modal');
		if (!modal)
			return;

		setTimeout(function() {
			updateRuleActionFrames(modal);
		}, 0);
	});
	domainListToggleRegistered = true;
}

function listConfiguredUpstreams(localResolvers) {
	var upstreams = (uci.sections('updns', 'upstream') || []).map(function(section) {
		var name = section.name || section['.name'];
		return { value: name, label: name + ' (' + (section.address || '') + ')' };
	});

	localResolvers.forEach(function(upstream) {
		upstreams.push({
			value: upstream.name,
			label: upstream.name + ' (' + upstream.address + ')'
		});
	});

	return upstreams;
}

function listNFTSets(reply) {
	var output = reply && reply.stdout || '';
	var sets = { ipv4: [], ipv6: [] };
	var seen = {};
	var table = null;
	var currentSet = null;

	if (reply && reply.error)
		return { values: [], ipv4Values: [], ipv6Values: [], error: reply.error };

	String(output).split(/\r?\n/).forEach(function(line) {
		var match;
		var wasInSet = !!currentSet;
		var startedSet = false;

		if (!currentSet) {
			match = line.match(/^\s*table\s+(\S+)\s+(\S+)\s*\{/);
			if (match) {
				table = { family: match[1], name: match[2] };
				return;
			}

			match = line.match(/^\s*set\s+(\S+)\s*\{/);
			if (match && table) {
				currentSet = { name: match[1], depth: 0, type: null };
				startedSet = true;
			}
		}

		if (currentSet) {
			match = line.match(/^\s*type\s+(.+?)\s*$/);
			if (match)
				currentSet.type = match[1];

			currentSet.depth += (line.match(/\{/g) || []).length;
			currentSet.depth -= (line.match(/\}/g) || []).length;
			if (currentSet.depth <= 0) {
				var family = currentSet.type === 'ipv4_addr' ? 'ipv4' :
					(currentSet.type === 'ipv6_addr' ? 'ipv6' : null);
				if (family) {
					var value = table.family + '/' + table.name + '/' + currentSet.name;
					if (!seen[value]) {
						seen[value] = true;
						sets[family].push({
							value: value,
							label: table.name + '/' + currentSet.name + ' (' + table.family + ')'
						});
					}
				}
				currentSet = null;
			}
		}

		if (!wasInSet && !startedSet && /^\s*}\s*$/.test(line))
			table = null;
	});

	sets.ipv4.sort(function(a, b) { return a.label.localeCompare(b.label); });
	sets.ipv6.sort(function(a, b) { return a.label.localeCompare(b.label); });
	return {
		values: sets.ipv4.concat(sets.ipv6),
		ipv4Values: sets.ipv4,
		ipv6Values: sets.ipv6,
		error: null
	};
}

function ruleBadge(kind, text, missing) {
	return E('span', {
		'class': 'updns-badge updns-badge-' + kind + (missing ? ' updns-badge-missing' : '')
	}, text);
}

function ruleBadges(rows) {
	rows = rows.filter(function(row) { return row.length; });
	return rows.length ? E('div', { 'class': 'updns-badge-rows' }, rows.map(function(row) {
		return E('div', { 'class': 'updns-badges' }, row);
	})) : '—';
}

function ruleMatchBadges(section_id) {
	if (uci.get('updns', section_id, 'domain_match') === '0')
		return ruleBadges([ [ ruleBadge('fallback', _('Do Not Match (Fallback Rule)')) ] ]);

	var known = {};
	(uci.sections('updns', 'domainlist') || []).forEach(function(item) {
		known[item.name || item['.name']] = true;
	});

	return ruleBadges([ getDomainListValues(uci.get('updns', section_id, 'domain_lists')).map(function(name) {
		return ruleBadge('list', name, !known[name]);
	}) ]);
}

function ruleOperationBadges(section_id, upstreamNames, nftSets) {
	if (isLocalAnswerAction(uci.get('updns', section_id, 'action')))
		return ruleBadges([ [ ruleBadge('local', _('Local Answer')) ] ]);

	var dnsBadges = [], nftBadges = [], ipBadges = [], ecsBadges = [];
	var ecs = uci.get('updns', section_id, 'ecs');
	if (ecs)
		ecsBadges.push(ruleBadge('ecs', 'ECS: ' + ecs));
	getDomainListValues(uci.get('updns', section_id, 'upstreams')).forEach(function(name) {
		dnsBadges.push(ruleBadge('upstream', 'DNS: ' + name, upstreamNames.indexOf(name) < 0));
	});
	[ [ 'ipv4_nftsets', 'NFT v4: ' ], [ 'ipv6_nftsets', 'NFT v6: ' ] ].forEach(function(item) {
		getDomainListValues(uci.get('updns', section_id, item[0])).forEach(function(value) {
			nftBadges.push(ruleBadge('nft', item[1] + value.split('/').slice(1).join('/'),
				nftSets.indexOf(value) < 0));
		});
	});
	if (uci.get('updns', section_id, 'add_upstream_ips') === '1')
		ipBadges.push(ruleBadge('upstreamip', _('Upstream DNS IPs → NFT')));

	return ruleBadges([ ecsBadges, dnsBadges, nftBadges, ipBadges ]);
}

function ruleReturnBadge(section_id) {
	var action = uci.get('updns', section_id, 'action') || 'ipv4+ipv6';
	var texts = {
		'nxdomain': _('NXDOMAIN Response'),
		'zeroip': _('Zero-IP Response'),
		'ipv4+ipv6': _('IPv4 + IPv6'),
		'ipv4only': _('IPv4 Only'),
		'ipv6only': _('IPv6 Only')
	};

	return ruleBadges([ [ ruleBadge('return', texts[action] || action) ] ]);
}

function isEmptyValue(value) {
	if (Array.isArray(value))
		return value.length === 0;

	return value == null || String(value).trim() === '';
}

function requireValue(option, message, skip) {
	var validate = option.validate;

	option.optional = true;
	option.validate = function(section_id, value) {
		if (isEmptyValue(value))
			return skip && skip() ? true : message;

		return validate ? validate.apply(this, arguments) : true;
	};
}

function addRuleColumn(section, key, title, render) {
	var option = section.option(form.DummyValue, key, title);
	option.modalonly = false;
	option.textvalue = render;
	return option;
}

function installRuleStyles() {
	if (document.getElementById('updns-rule-styles'))
		return;

	var colors = {
		list: [ '#F1F3F5', '#495057' ], fallback: [ 'rgba(230,126,34,.15)', 'inherit', 'rgba(230,126,34,.55)' ],
		upstream: [ '#E0E7FF', '#3730A3' ], nft: [ '#FFF1DB', '#996000' ], ecs: [ '#CCFBF1', '#115E59' ],
		upstreamip: [ '#FEF9C3', '#854D0E' ], local: [ '#E0F2FE', '#0369A1' ], 'return': [ '#E6F4EA', '#267342' ]
	};
	var css = [
		'.updns-badge-rows{display:flex;flex-direction:column;gap:4px;align-items:flex-start}',
		'.updns-badges{display:flex;flex-wrap:wrap;gap:4px}',
		'.updns-badge{display:inline-block;padding:1px 8px;border:1px solid transparent;border-radius:10px;font-size:90%;line-height:1.6;white-space:nowrap}',
		'.updns-badge-missing{border-color:#e74c3c !important;background:#fde8e6 !important;color:#c0392b !important;text-decoration:line-through}'
	];
	Object.keys(colors).forEach(function(kind) {
		var c = colors[kind];
		css.push('.updns-badge-' + kind + '{background:' + c[0] + ';color:' + c[1] +
			';border-color:' + (c[2] || c[0]) + '}');
	});
	document.head.appendChild(E('style', { 'id': 'updns-rule-styles' }, css.join('')));
}

function addRuntimeUpstreamRows(section, upstreams) {
	if (!upstreams.length)
		return;

	var body = section.querySelector('table tbody');
	if (!body)
		return;

	var headers = section.querySelectorAll('thead tr.cbi-section-table-titles th');
	var descriptions = section.querySelectorAll('thead tr.cbi-section-table-descr th');
	var fields = [ 'name', 'address', 'protocol', 'timeout' ];

	upstreams.slice().reverse().forEach(function(upstream) {
		var automaticTitle = _('Automatically generated; cannot be edited, deleted, or reordered.');
		var row = E('tr', { 'class': 'tr cbi-section-table-row updns-runtime-upstream' }, [
			E('td', { 'class': 'td cbi-value-field' }, upstream.name),
			E('td', { 'class': 'td cbi-value-field' }, upstream.address),
			E('td', { 'class': 'td cbi-value-field' }, 'UDP'),
			E('td', { 'class': 'td cbi-value-field' }, '5'),
			E('td', { 'class': 'td cbi-section-table-cell nowrap cbi-section-actions' },
				E('div', {}, [
					E('button', {
						'type': 'button',
						'class': 'cbi-button drag-handle center',
						'disabled': true,
						'draggable': false,
						'title': automaticTitle,
						'style': 'cursor:default; user-select:none; -webkit-user-select:none; display:inline-block;'
					}, '☰'),
					E('button', {
						'type': 'button',
						'class': 'btn cbi-button cbi-button-edit',
						'disabled': true,
						'title': automaticTitle
					}, _('Edit')),
					E('button', {
						'type': 'button',
						'class': 'btn cbi-button cbi-button-remove',
						'disabled': true,
						'title': automaticTitle
					}, _('Delete'))
				]))
		]);
		fields.forEach(function(field, index) {
			row.cells[index].setAttribute('data-name', field);
			row.cells[index].setAttribute('data-widget', 'CBI.DummyValue');
			if (headers[index])
				row.cells[index].setAttribute('data-title', headers[index].textContent);
			if (descriptions[index])
				row.cells[index].setAttribute('data-description', descriptions[index].textContent);
		});
		body.insertBefore(row, body.firstChild);
	});
}

function badgeIcon(pathData) {
	var svg = document.createElementNS('http://www.w3.org/2000/svg', 'svg');
	var attributes = {
		viewBox: '0 0 24 24',
		fill: 'none',
		stroke: 'currentColor',
		'stroke-width': '1.7',
		'stroke-linecap': 'round',
		'stroke-linejoin': 'round',
		'aria-hidden': 'true',
		focusable: 'false'
	};
	Object.keys(attributes).forEach(function(name) {
		svg.setAttribute(name, attributes[name]);
	});
	var path = document.createElementNS(svg.namespaceURI, 'path');
	path.setAttribute('d', pathData);
	svg.appendChild(path);
	return svg;
}

function domainListSourceBadge(remote) {
	var path = remote
		? 'M10 13a5 5 0 0 0 7.1.5l2.4-2.4a5 5 0 0 0-7.1-7.1l-1.4 1.4M14 11a5 5 0 0 0-7.1-.5l-2.4 2.4a5 5 0 0 0 7.1 7.1l1.4-1.4'
		: 'M6 3h8l4 4v14H6zM14 3v5h4M9 12h6M9 16h6';
	return E('span', {
		'class': 'updns-protocol updns-source updns-source-' + (remote ? 'url' : 'local')
	}, [ badgeIcon(path), remote ? _('Resource URL') : _('Local File') ]);
}

function formatUpstreamProtocols(section) {
	var labels = {
		udp: 'UDP',
		tcp: 'TCP',
		dot: 'DoT',
		doh: 'DoH'
	};
	var paths = {
		udp: 'M4 8h14m-4-4 4 4-4 4M6 16h8',
		tcp: 'M4 7h16m-4-4 4 4-4 4M20 17H4m4-4-4 4 4 4',
		dot: 'M7 10V7a5 5 0 0 1 10 0v3M5 10h14v11H5zM12 14v3',
		doh: 'M7 10V7a5 5 0 0 1 10 0v3M5 10h14v11H5zM12 14v3'
	};

	if (!document.getElementById('updns-protocol-styles')) {
		document.head.appendChild(E('style', { 'id': 'updns-protocol-styles' }, [
			'.updns-protocol{display:inline-flex;align-items:center;gap:5px;padding:3px 9px;border:1px solid;border-radius:999px;font-size:12px;font-weight:600;line-height:1.4;white-space:nowrap;vertical-align:middle}',
			'.updns-protocol svg{width:14px;height:14px;flex:none}',
			'.updns-protocol-udp{background:rgba(217,119,6,.10);color:#b45309;border-color:rgba(217,119,6,.26)}',
			'.updns-protocol-tcp{background:rgba(22,163,74,.10);color:#15803d;border-color:rgba(22,163,74,.26)}',
			'.updns-protocol-dot{background:#e8f5fb;color:#075985;border-color:#8ecae6}',
			'.updns-protocol-doh{background:rgba(37,99,235,.10);color:#2563eb;border-color:rgba(37,99,235,.26)}',
			'.updns-source{min-width:8.5em;box-sizing:border-box;justify-content:center}',
			'.updns-source-local{background:rgba(100,116,139,.10);color:#475569;border-color:rgba(100,116,139,.28)}',
			'.updns-source-url{background:rgba(37,99,235,.10);color:#2563eb;border-color:rgba(37,99,235,.26)}'
		].join('')));
	}

	section.querySelectorAll('th[data-sortable-row]').forEach(function(header) {
		header.removeAttribute('data-sortable-row');
	});

	section.querySelectorAll('tbody tr.cbi-section-table-row').forEach(function(row) {
		var cell = row.cells[2];
		var protocol = cell && String(cell.textContent).trim().toLowerCase();
		if (!labels[protocol])
			return;

		cell.textContent = '';
		cell.appendChild(E('span', { 'class': 'updns-protocol updns-protocol-' + protocol }, [
			badgeIcon(paths[protocol]), labels[protocol]
		]));
	});
}

function addStatusStyles() {
	if (document.getElementById('updns-status-styles'))
		return;

	document.head.appendChild(E('style', { 'id': 'updns-status-styles' }, [
		'.updns-status-section{margin-bottom:18px}',
		'.updns-status-grid{display:grid;grid-template-columns:max-content max-content;gap:8px 10px;align-items:center}',
		'.updns-status-label,.updns-status-value{margin:0}',
		'.updns-status-icon{margin-right:6px;vertical-align:middle}',
		'.cbi-map-tabbed{margin-bottom:18px}',
	].join('')));
}

function operationMode(port) {
	port = port || '153';
	if (!/^\d+$/.test(port) || +port < 1 || +port > 65535)
		return null;
	return +port === 53 ? 'local' : (+port === 153 ? 'dnsmasq' : 'custom');
}

function configuredModeLabel() {
	switch (operationMode(uci.get('updns', 'general', 'port'))) {
	case 'local':
		return _('Local DNS Server');
	case 'dnsmasq':
		return _('dnsmasq Upstream');
	case 'custom':
		return _('Custom Port');
	default:
		return _('Unavailable');
	}
}

function serviceRunning(status) {
	var service = status && status.updns;
	var instances = service && service.instances || {};
	return Object.keys(instances).some(function(name) {
		return instances[name].running === true;
	});
}

function readServiceStatus() {
	function readService() {
		return callServiceList('updns').catch(function(error) {
			return { error: error };
		});
	}

	return readService().then(function(status) {
		if (status.error || serviceRunning(status) || uci.get('updns', 'general', 'enabled') !== '1')
			return { status: status, applying: false };

		return fs.exec('/usr/bin/flock', [
			'-n', '/var/lock/updns-integration.lock', '/bin/true'
		]).then(function(result) {
			if (result.code === 1 && !result.stderr)
				return { status: status, applying: true };
			if (result.code !== 0)
				return { status: { error: new Error('Failed to check integration lock') }, applying: false };
			return readService().then(function(current) {
				return { status: current, applying: false };
			});
		}).catch(function(error) {
			return { status: { error: error }, applying: false };
		});
	});
}

function serviceState(result, enabled) {
	if (result.status.error)
		return { icon: '⚪', label: _('Unavailable') };
	if (serviceRunning(result.status))
		return { icon: '🟢', label: _('Running') };
	if (!enabled)
		return { icon: '🔴', label: _('Stopped') };
	if (result.applying)
		return { icon: '🟡', label: _('Applying') };
	return { icon: '⚪', label: _('Unavailable') };
}

function arrangeTabbedMap(node, data, localResolvers) {
	var sections = Array.from(node.children).filter(function(child) {
		return child.classList.contains('cbi-section');
	});
	var service = data[1];
	var running = serviceRunning(service.status);
	var enabled = uci.get('updns', 'general', 'enabled') === '1';
	var state = serviceState(service, enabled);
	var cache = !service.status.error
		? (running && data[2] && !data[2].error
			? String(data[2]).trim()
			: (running ? _('Unavailable') : '0'))
		: _('Unavailable');
	var status = E('div', { 'class': 'cbi-section updns-status-section' }, [
		E('h3', {}, _('Running Status')),
		E('div', { 'class': 'updns-status-grid' }, [
			E('p', { 'class': 'updns-status-label' }, _('Service Status')),
			E('p', { 'class': 'updns-status-value', 'id': 'updns-service-state' }, [
					E('span', {
						'class': 'updns-status-icon',
						'id': 'updns-service-icon',
						'aria-hidden': 'true'
					}, state.icon),
					E('span', { 'id': 'updns-service-label' }, state.label)
			]),
			E('p', { 'class': 'updns-status-label' }, _('Operation Mode')),
			E('p', { 'class': 'updns-status-value', 'id': 'updns-operation-mode' }, configuredModeLabel()),
			E('p', { 'class': 'updns-status-label' }, _('Cached Entries')),
			E('p', { 'class': 'updns-status-value' }, [
				E('span', { 'id': 'updns-cache-count' }, cache)
			])
		])
	]);
	var tabTitles = [
		_('Settings and Operation'),
		_('Upstream DNS'),
		_('Domain Lists'),
		_('Cache'),
		_('Logging')
	];

	if (sections.length !== 6) {
		node.appendChild(E('p', { 'class': 'alert-message warning' },
			_('The configuration sections could not be arranged into tabs.')));
		return node;
	}

	addStatusStyles();
	addRuntimeUpstreamRows(sections[1], localResolvers);
	formatUpstreamProtocols(sections[1]);
	sections[1].querySelectorAll('thead tr.cbi-section-table-descr').forEach(function(row) {
		row.classList.add('hidden');
	});

	var tabGroup = E('div', { 'class': 'cbi-map-tabbed' });
	var panes = E('div', { 'class': 'cbi-map-tabbed-content' });
	var rules = sections[5];

	sections.slice(0, 5).forEach(function(section, index) {
		var pane = E('div', {
			'data-tab': 'updns-' + index,
			'data-tab-title': tabTitles[index]
		});
		section.remove();
		pane.appendChild(section);
		panes.appendChild(pane);
	});

	rules.remove();
	tabGroup.appendChild(panes);
	node.appendChild(status);
	node.appendChild(tabGroup);
	node.appendChild(rules);
	ui.tabs.initTabGroup(panes.childNodes);

	return node;
}

function refreshFallbackRuleControls(root) {
	updateFallbackDragHandles(root);
}

function updateRuntimeStatus(root) {
	if (!root)
		return Promise.resolve();

	return Promise.all([
		readServiceStatus(),
		callCacheSize('/tmp/updns_cache_size').catch(function(error) {
			return { error: error };
		})
	]).then(function(data) {
		var service = data[0];
		var running = serviceRunning(service.status);
		var state = root.querySelector('#updns-service-state');
		var icon = root.querySelector('#updns-service-icon');
		var label = root.querySelector('#updns-service-label');
		var mode = root.querySelector('#updns-operation-mode');
		var cache = root.querySelector('#updns-cache-count');
		var enabled = uci.get('updns', 'general', 'enabled') === '1';

		if (state && icon && label) {
			var display = serviceState(service, enabled);
			icon.textContent = display.icon;
			label.textContent = display.label;
		}
		if (mode)
			mode.textContent = configuredModeLabel();
		if (cache) {
			if (service.status.error)
				cache.textContent = _('Unavailable');
			else if (!running)
				cache.textContent = '0';
			else
				cache.textContent = data[1] && !data[1].error
					? String(data[1]).trim()
					: _('Unavailable');
		}
	});
}

return view.extend({

	load: function() {
		var config = uci.load('updns').then(function() {
			if (uci.get('updns', 'general', 'use_local_resolv') !== '1')
				return { resolv: '', error: null };

			var path = uci.get('updns', 'general', 'local_resolv_file') ||
				'/tmp/resolv.conf.d/resolv.conf.auto';

			return rpc.declare({
				object: 'file',
				method: 'read',
				params: [ 'path' ],
				expect: { data: '' }
			})(path).then(function(reply) {
				return { resolv: reply || '', error: null };
			}).catch(function(error) {
				return { resolv: '', error: error };
			});
		});

		return Promise.all([
			config,
			config.then(readServiceStatus),
			callCacheSize('/tmp/updns_cache_size').catch(function(error) {
				return { error: error };
			}),
			fs.exec('/usr/sbin/nft', [ 'list', 'sets' ]).catch(function(error) {
				return { error: error, stdout: '' };
			})
		]);
	},

	render: function(data) {
		installRuleOrderGuard();
		moveFallbackRuleToLast();

		var resolv = data[0] || {};
		var configuredUpstreams = uci.sections('updns', 'upstream') || [];
		var localResolvers = parseLocalResolvers(resolv.resolv, configuredUpstreams);
		var nftResult = listNFTSets(data[3]);
		var m = new form.Map('updns', _('Turnout DNS'),
			_('Turnout DNS (application name: updns) is a local DNS server for OpenWrt. Compared with dnsmasq, it offers more flexible DNS routing and nftables set integration, along with DoT/DoH upstream support, proactive prefetching, ad blocking, and DNS auditing.'));
		var s, o, ipv4NFTOption, ipv6NFTOption;
		var dynamicOptionRefreshers = [];

		s = m.section(form.NamedSection, 'general', 'updns', _('Settings and Operation'));
		o = s.option(form.Flag, 'enabled', _('Enable updns'),
			_('Start or stop the updns service.'));
		o.default = '0';
		o.rmempty = false;
		var modeDescriptions = {
			'local': _('updns listens on local port 53 to provide DNS resolution for network clients.'),
			'dnsmasq': _('updns listens on local port 153, and dnsmasq forwards DNS requests to it.'),
			'custom': _('updns listens independently for DNS requests on the specified port for other services or clients.')
		};
		var mode = s.option(form.ListValue, '_operation_mode', _('Operation Mode'));
		mode.value('local', _('Local DNS Server'));
		mode.value('dnsmasq', _('dnsmasq Upstream'));
		mode.value('custom', _('Custom Port'));
		mode.rmempty = false;
		mode.load = function(section_id) {
			return operationMode(this.map.data.get('updns', section_id, 'port')) || 'custom';
		};
		mode.write = mode.remove = function() {};
		var renderModeFrame = mode.renderFrame;
		mode.renderFrame = function(section_id) {
			this.description = modeDescriptions[this.cfgvalue(section_id)];
			return renderModeFrame.apply(this, arguments);
		};

		var port = s.option(form.Value, 'port', _('Port'),
			_('UDP and TCP port on which updns accepts DNS queries.'));
		port.datatype = 'port';
		port.default = '153';
		port.rmempty = false;
		port.validate = function(section_id, value) {
			if (!/^\d+$/.test(value) || +value < 1 || +value > 65535)
				return _('Enter a port between 1 and 65535.');
			if ((mode.formvalue(section_id) || mode.cfgvalue(section_id)) === 'custom' &&
			    (+value === 53 || +value === 153))
				return _('Custom port must not be 53 or 153.');
			return true;
		};
		var parsePort = port.parse;
		port.parse = function(section_id) {
			this.triggerValidation(section_id);
			return parsePort.apply(this, arguments);
		};
		var customPort = '';
		var previousMode;
		var renderPortWidget = port.renderWidget;
		port.renderWidget = function(section_id, option_index, cfgvalue) {
			previousMode = mode.cfgvalue(section_id);
			customPort = previousMode === 'custom' ? String(cfgvalue) : '';
			var node = renderPortWidget.apply(this, arguments);
			node.querySelector('input').disabled = previousMode !== 'custom' || this.map.readonly;
			return node;
		};
		mode.onchange = function(ev, section_id, value) {
			var widget = port.getUIElement(section_id);
			var field = this.map.findElement('data-field', this.cbid(section_id));
			if (!widget)
				return;
			if (previousMode === 'custom')
				customPort = widget.getValue();
			widget.setValue(value === 'local' ? '53' : (value === 'dnsmasq' ? '153' : customPort));
			widget.node.querySelector('input').disabled = value !== 'custom' || this.map.readonly;
			previousMode = value;
			if (field)
				field.querySelector('.cbi-value-description').textContent = modeDescriptions[value];
			widget.triggerValidation();
		};
		o = s.option(form.Flag, 'use_local_resolv', _('Use Local Resolv File'),
			_('Automatically load nameservers from the resolver file below as UDP upstreams and check for changes while running.'));
		o.default = '1';
		o.rmempty = false;
		o = s.option(form.Value, 'local_resolv_file', _('Local Resolv File'),
			_('Path to a standard resolv.conf file. Its nameserver entries are loaded automatically.'));
		o.default = '/tmp/resolv.conf.d/resolv.conf.auto';
		o.depends('use_local_resolv', '1');
		o = s.option(form.ListValue, 'query_strategy', _('Upstream DNS Selection Strategy'),
			_('Defines how upstream DNS servers are selected within a rule. If no rule matches, the entire upstream DNS list is used. Dynamic Scheduling selects and reuses well-performing upstreams; Strict Order tries upstreams in their configured order; Concurrent Queries uses the first valid response.'));
		o.value('0', _('Dynamic Scheduling'));
		o.value('1', _('Strict Order'));
		o.value('2', _('Concurrent Query'));
		o.default = '2';
		o.rmempty = false;

		s = m.section(form.GridSection, 'upstream', _('Upstream DNS'));
		s.addremove = true;
		s.anonymous = true;
		s.sortable = true;
		var handleUpstreamTouchMove = s.handleTouchMove;
		s.handleTouchMove = function() {
			var result = handleUpstreamTouchMove.apply(this, arguments);
			this.map.root.querySelectorAll('.updns-runtime-upstream').forEach(function(row) {
				row.classList.remove('drag-over-above', 'drag-over-below');
			});
			return result;
		};
		s.description = localResolvers.length
			? _('Nameservers automatically loaded from the local resolver file: %s').format(
				localResolvers.map(function(upstream) {
					return upstream.address + ' (' + upstream.name + ')';
				}).join(', '))
			: resolv.error
				? _('Could not read the local resolver file: %s').format(String(resolv.error))
				: _('Local resolver nameservers are added here automatically when enabled and available.');
		o = s.option(form.Value, 'name', _('Name'),
			_('Unique identifier used by rules to select this upstream.'));
		o.rmempty = false;
		o = s.option(form.Value, 'address', _('Address'),
			_('UDP/TCP default to port 53, DoT to 853, and HTTPS/DoH to 443. Use host:port for custom DNS ports (IPv6: [2001:db8::1]:5353); for DoH, enter a full URL such as https://dns.example:8443/dns-query.'));
		o.rmempty = false;
		o = s.option(form.ListValue, 'protocol', _('Protocol'),
			_('Transport protocol used to send DNS queries to this server.'));
		o.value('udp', 'UDP');
		o.value('tcp', 'TCP');
		o.value('dot', 'DoT');
		o.value('doh', 'DoH');
		o.default = 'doh';
		o.rmempty = false;
		o = s.option(form.Value, 'timeout', _('Timeout'),
			_('Maximum number of seconds to wait for a response from this upstream.'));
		o.datatype = 'uinteger';
		o.default = '5';
		o.rmempty = false;

		s = m.section(form.GridSection, 'domainlist', _('Domain Lists'));
		s.addremove = true;
		s.anonymous = true;
		s.sortable = true;
		s.nodescriptions = true;
		o = s.option(form.Value, 'name', _('Name'),
			_('A unique identifier shown in rule selectors.'));
		o.rmempty = false;
		o.validate = function(section_id, value) {
			var name = String(value || '').trim();
			if (!name)
				return _('A domain list name is required.');

			var duplicate = (uci.sections('updns', 'domainlist') || []).some(function(section) {
				return section['.name'] !== section_id &&
					String(section.name || '').trim().toLowerCase() === name.toLowerCase();
			});
			return duplicate ? _('Domain list names must be unique.') : true;
		};
		addRuleColumn(s, '_path', _('Path'), function(section_id) {
			return domainListPath(uci.get('updns', section_id) || {});
		});
		addRuleColumn(s, '_source', _('List Source'), function(section_id) {
			return domainListSourceBadge(!!uci.get('updns', section_id, 'url'));
		});
		addRuleColumn(s, '_status', _('Update Time'), function(section_id) {
			return domainListStatusText(domainListStatuses[uci.get('updns', section_id, 'name')]);
		});

		o = s.option(form.ListValue, 'source', _('List Source'));
		o.modalonly = true;
		o.value('local', _('Local File'));
		o.value('url', _('Resource URL'));
		o.default = 'local';
		o.rmempty = false;
		o.cfgvalue = function(section_id) {
			return uci.get('updns', section_id, 'url') ? 'url' : 'local';
		};
		o.write = function() {};

		o = s.option(form.Value, 'url', _('URL'),
			_('Download a plain-text domain list from this URL.'));
		o.modalonly = true;
		o.depends('source', 'url');
		o.rmempty = false;
		o.validate = function(section_id, value) {
			try {
				var parsed = new URL(value);
				return (parsed.protocol === 'http:' || parsed.protocol === 'https:') &&
					!parsed.username && !parsed.password ? true : _('Enter a valid HTTP or HTTPS URL without credentials.');
			} catch (error) {
				return _('Enter a valid HTTP or HTTPS URL without credentials.');
			}
		};

		o = s.option(form.FileUpload, 'file', _('Path'),
			_('Select or upload a domain list file, one domain per line.'));
		o.modalonly = true;
		o.depends('source', 'local');
		o.root_directory = '/etc/updns/domainlists';
		o.enable_upload = true;
		o.enable_delete = true;
		o.datatype = 'file';
		o.rmempty = false;
		o.retain = true;
		o.validate = function(section_id, value) {
			return value && domainListPathConflict(section_id, value, false)
				? _('This path is already used by a URL list.') : true;
		};

		var directoryOption = s.option(form.DirectoryPicker, 'directory', _('Save Directory'));
		directoryOption.modalonly = true;
		directoryOption.depends('source', 'url');
		directoryOption.root_directory = '/etc/updns/domainlists';
		directoryOption.default = '/etc/updns/domainlists';
		directoryOption.rmempty = false;
		directoryOption.forcewrite = true;
		directoryOption.write = function() {};
		directoryOption.remove = function() {};
		var renderDirectoryWidget = directoryOption.renderWidget;
		directoryOption.renderWidget = function() {
			return Promise.resolve(renderDirectoryWidget.apply(this, arguments)).then(function(element) {
				var widget = L.dom.findClassInstance(element);
				var renderListing = widget.renderListing;
				// LuCI's directory picker otherwise displays non-selectable files.
				widget.renderListing = function(container, path, entries) {
					renderListing.call(this, container, path, entries.filter(function(entry) {
						return entry.type === 'directory';
					}));
					var emptyMessage = container.querySelector('ul > em');
					if (emptyMessage)
						emptyMessage.remove();
					container.querySelectorAll('li > div:last-child button').forEach(function(button) {
						button.remove();
					});
					var confirmButton = E('button', {
						'type': 'button',
						'class': 'btn cbi-button cbi-button-positive',
						'click': function(ev) {
							ev.preventDefault();
							confirmButton.disabled = true;
							return fs.stat(path).then(function(stat) {
								if (!stat || stat.type !== 'directory')
									throw new Error(_('The selected path is not a directory.'));
								if (container.classList.contains('open') && container.contains(confirmButton))
									widget.handleSelect(path, stat, ev);
							}).catch(function(error) {
								ui.addNotification(null, E('p', {}, [
									_('Could not select the directory: %s').format(String(error))
								]), 'danger');
							}).finally(function() {
								confirmButton.disabled = false;
							});
						}
					}, _('Confirm'));
					var actions = container.querySelector('div.right');
					actions.insertBefore(confirmButton, actions.firstChild);
				};
				return element;
			});
		};
		directoryOption.cfgvalue = function(section_id) {
			var section = uci.get('updns', section_id) || {};
			var path = absoluteDomainListPath(domainListPath(section));
			return path ? (path.substring(0, path.lastIndexOf('/')) || '/') : '/etc/updns/domainlists';
		};
		var filenameOption = s.option(form.Value, 'filename', _('File Name'));
		filenameOption.modalonly = true;
		filenameOption.depends('source', 'url');
		filenameOption.rmempty = false;
		filenameOption.forcewrite = true;
		filenameOption.write = function(section_id, value) {
			var directory = this.map.lookupOption('directory', section_id)[0].formvalue(section_id);
			return this.map.data.set('updns', section_id, 'file', directory.replace(/\/+$/, '') + '/' + value);
		};
		filenameOption.remove = function() {};
		filenameOption.cfgvalue = function(section_id) {
			var section = uci.get('updns', section_id) || {};
			var path = domainListPath(section);
			return path.substring(path.lastIndexOf('/') + 1);
		};
		filenameOption.validate = function(section_id, value) {
			if (value && (value === '.' || value === '..' || value.indexOf('/') !== -1))
				return _('Enter a file name without a path.');
			var directory = this.map.lookupOption('directory', section_id);
			var dir = directory && directory[0].formvalue(section_id);
			return value && dir && domainListPathConflict(section_id, dir + '/' + value, true)
				? _('This path is already used by another domain list.') : true;
		};

		o = s.option(form.Value, 'update_interval', _('Update Interval'),
			_('Hours between updates. Set to 0 to disable periodic updates.'));
		o.modalonly = true;
		o.depends('source', 'url');
		o.default = '24';
		o.datatype = 'uinteger';
		o.rmempty = false;

		var handleDomainListModalSave = s.handleModalSave;
		s.handleModalSave = function() {
			var args = arguments, section = this;
			var modal = Array.from(document.querySelectorAll('.modal')).find(function(frame) {
				return getComputedStyle(frame).visibility !== 'hidden' &&
					frame.querySelector('.cbi-value[data-name="source"] select');
			});
			var nameInput = modal && modal.querySelector('.cbi-value[data-name="name"] input');
			var id = nameInput && nameInput.id.split('.')[3];
			if (id) {
				args[0].checkDepends();
				var valid = true;
				args[0].children[0].children.forEach(function(option) {
					if (!option.isActive(id))
						return;
					option.triggerValidation(id);
					var value = option.formvalue(id);
					if (!option.isValid(id) ||
						((value == null || value === '') && !option.rmempty && !option.optional))
						valid = false;
				});
				if (!valid)
					return Promise.resolve();
			}
			var source = modal && modal.querySelector('.cbi-value[data-name="source"] select');
			var urlInput = modal && modal.querySelector('.cbi-value[data-name="url"] input');
			var localFile = id && args[0].lookupOption('file', id);
			var localPath = localFile && localFile[0].formvalue(id);
			if (id && source && source.value === 'local' && localPath &&
				!domainListPathConflict(id, localPath, false) &&
				(uci.sections('updns', 'domainlist') || []).some(function(other) {
					return other['.name'] !== id && !other.url &&
						absoluteDomainListPath(domainListPath(other)) === absoluteDomainListPath(localPath);
				}))
				ui.addNotification(null, E('p', {}, [ _('This local file is also used by another domain list.') ]), 'warning');
			var directory = id && args[0].lookupOption('directory', id);
			var fileName = id && args[0].lookupOption('filename', id);
			var dir = directory && directory[0].formvalue(id);
			var filename = fileName && fileName[0].formvalue(id);
			if (!id || !source || source.value !== 'url' || !dir || !filename ||
				!nameInput.value.trim() || !urlInput || !urlInput.value.trim() ||
				filename.indexOf('/') !== -1 || filename === '.' || filename === '..' ||
				domainListPathConflict(id, dir + '/' + filename, true))
				return handleDomainListModalSave.apply(section, args);
			var path = dir.replace(/\/+$/, '') + '/' + filename;
			var existing = uci.get('updns', id) || {};
			if (existing.url && absoluteDomainListPath(domainListPath(existing)) === absoluteDomainListPath(path))
				return handleDomainListModalSave.apply(section, args);
			return fs.stat(path).then(function() {
				if (window.confirm(_('The file already exists. Allow URL updates to replace it?')))
					return handleDomainListModalSave.apply(section, args);
			}, function(error) {
				if (error.name === 'NotFoundError')
					return handleDomainListModalSave.apply(section, args);
				ui.addNotification(null, E('p', {}, [ _('Could not check the destination file: %s').format(String(error)) ]), 'danger');
			});
		};

		s = m.section(form.NamedSection, 'general', 'updns', _('Cache'));
		o = s.option(form.Flag, 'cache_enabled', _('Enable Cache'),
			_('Enable or disable DNS caching.'));
		o.default = '1';
		o.rmempty = false;
		o = s.option(form.Value, 'cache_size', _('Cache Size'),
			_('Maximum number of DNS entries kept in the cache.'));
		o.datatype = 'uinteger';
		o.default = '2048';
		o.depends('cache_enabled', '1');
		o = s.option(form.MultiValue, 'cache_rr', _('Cache DNS Record Types'),
			_('By default, updns caches A, AAAA, CNAME, SRV, HTTPS and SVCB DNS records. Select the query types to cache; unselected types are still resolved but are not cached.'));
		var cacheRRTypes = [
			'A', 'AAAA', 'AFSDB', 'AMTRELAY', 'ANY', 'APL', 'ATMA', 'AVC',
			'CAA', 'CDNSKEY', 'CDS', 'CERT', 'CNAME', 'CSYNC', 'DHCID', 'DLV',
			'DNAME', 'DNSKEY', 'DS', 'EID', 'EUI48', 'EUI64', 'GID', 'GPOS',
			'HINFO', 'HIP', 'HTTPS', 'IPSECKEY', 'ISDN', 'KEY', 'KX',
			'L32', 'L64', 'LOC', 'LP', 'MB', 'MD', 'MF',
			'MG', 'MINFO', 'MR', 'MX', 'NAPTR', 'NID', 'NIMLOC', 'NINFO',
			'NS', 'NSAP-PTR', 'NSEC', 'NSEC3', 'NSEC3PARAM', 'NULL', 'NXT',
			'OPENPGPKEY', 'PTR', 'PX', 'RKEY', 'RP', 'RRSIG', 'RT',
			'SIG', 'SMIMEA', 'SOA', 'SPF', 'SRV', 'SSHFP', 'SVCB', 'TA',
			'TALINK', 'TLSA', 'TXT', 'UID', 'UINFO', 'UNSPEC',
			'URI', 'X25', 'ZONEMD'
		];
		cacheRRTypes.forEach(function(type) { o.value(type); });
		o.default = [ 'A', 'AAAA', 'CNAME', 'SRV', 'HTTPS', 'SVCB' ];
		o.optional = false;
		o.rmempty = false;
		o.retain = true;
		o.create = true;
		o.validate = function(section_id, value) {
			var values = String(value || '').trim().split(/\s+/);
			var valid = values.every(function(value) {
				var name = value.toUpperCase();
				if (cacheRRTypes.indexOf(name) !== -1)
					return true;
				if (!/^(TYPE)?[0-9]+$/.test(name))
					return false;
				var number = Number(name.replace(/^TYPE/, ''));
				return number >= 1 && number <= 65534 &&
					[ 41, 249, 250, 251, 252, 253, 254 ].indexOf(number) === -1;
			});
			return valid ? true : _('Enter a supported DNS query type name or number.');
		};
		o.depends('cache_enabled', '1');
		o = s.option(form.Flag, 'cache_prefetch', _('Cache Prefetch'),
			_('Refresh cached records shortly before their TTL expires.'));
		o.default = '1';
		o.depends('cache_enabled', '1');

		s = m.section(form.NamedSection, 'general', 'updns', _('Logging'));
		o = s.option(form.Flag, 'log_query', _('Log Queries'),
			_('Write individual DNS queries to the system log. Disabled by default.'));
		o.default = '0';
		o.rmempty = false;
		o = s.option(form.ListValue, 'log_level', _('Log Level'),
			_('Minimum severity written to stdout/stderr and the system log.'));
		o.value('debug', _('Debug'));
		o.value('info', _('Info'));
		o.value('warn', _('Warning'));
		o.value('error', _('Error'));
		o.default = 'info';

		s = m.section(form.GridSection, 'rule', _('Rules'));
		s.addremove = true;
		s.anonymous = true;
		s.sortable = true;
		s.description = _('Drag domain-matching rules to change their evaluation order. The first matching rule is applied. A fallback rule is always kept at the bottom and is used only when no domain-matching rule matches.');
		var upstreamNames = listConfiguredUpstreams(localResolvers).map(function(item) { return item.value; });
		var nftValues = nftResult.values.map(function(item) { return item.value; });
		installRuleStyles();
		addRuleColumn(s, '_col_name', _('Name'), function(section_id) {
			return E('strong', {}, uci.get('updns', section_id, 'name') || section_id);
		});
		addRuleColumn(s, '_col_match', _('Rule Match Conditions'), ruleMatchBadges);
		addRuleColumn(s, '_col_operation', _('Rule Operations'), function(section_id) {
			return ruleOperationBadges(section_id, upstreamNames, nftValues);
		});
		addRuleColumn(s, '_col_return', _('Rule Return Result'), ruleReturnBadge);
		o = s.option(form.Value, 'name', _('Rule Name'),
			_('A short name shown in logs and CLI output.'));
		o.rmempty = false;
		o.modalonly = true;
		o = addDynamicMultiValueOption(s, 'domain_lists', _('If the Domain Matches'),
			_('Select one or more domain lists. A match in any selected list triggers this rule. Select "Do Not Match (Fallback Rule)" to skip domain matching; the rule then becomes the only fallback rule and applies last, when no other rule matches, It cannot be combined with domain lists.'),
			listDomainLists, dynamicOptionRefreshers);
		o.rmempty = false;
		o.modalonly = true;
		o.forcewrite = true;
		o.cfgvalue = function(section_id) {
			if (uci.get('updns', section_id, 'domain_match') === '0')
				return [ NO_MATCH ];
			return uci.get('updns', section_id, 'domain_lists');
		};
		o.write = function(section_id, value) {
			var values = getDomainListValues(value);
			if (values.indexOf(NO_MATCH) !== -1) {
				uci.set('updns', section_id, 'domain_match', '0');
				uci.unset('updns', section_id, 'domain_lists');
			}
			else {
				uci.set('updns', section_id, 'domain_match', '1');
				uci.set('updns', section_id, 'domain_lists', values);
			}
			return Promise.resolve();
		};
		o.remove = function() {
			return Promise.resolve();
		};
		var domainListsTextvalue = o.textvalue;
		o.textvalue = function(section_id) {
			if (uci.get('updns', section_id, 'domain_match') === '0')
				return _('Do Not Match (Fallback Rule)');
			return domainListsTextvalue.apply(this, arguments);
		};
		var renderDomainListsFrame = o.renderFrame;
		o.renderFrame = function(section_id) {
			var frame = renderDomainListsFrame.apply(this, arguments);
			markUnavailableDomainLists(frame, section_id);
			frame.dataset.hadNoMatch =
				uci.get('updns', section_id, 'domain_match') === '0' ? '1' : '0';
			return frame;
		};
		o.validate = function(section_id, value) {
			var selected = getDomainListValues(value);
			var current = (uci.sections('updns', 'rule') || []).find(function(rule) {
				return rule['.name'] === section_id;
			});
			var currentValues = current && isFallbackRule(current)
				? [ NO_MATCH ]
				: getDomainListValues(current && current.domain_lists);
			var owners = listDomainListOwners(section_id);

			if (selected.indexOf(NO_MATCH) !== -1 && selected.length > 1)
				return _('"Do Not Match (Fallback Rule)" cannot be combined with domain lists.');

			for (var i = 0; i < selected.length; i++) {
				var owner = owners[selected[i]];
				if (owner && selected[i] === NO_MATCH && currentValues.indexOf(NO_MATCH) === -1)
					return _('Only one fallback rule is allowed.');
				if (owner && currentValues.indexOf(selected[i]) === -1)
					return _('Domain list %s is already used by rule %s.').format(selected[i], owner);
			}

			return true;
		};
		o = s.option(form.ListValue, 'block', _('Block'),
			_('Answer matching domains locally without querying upstream DNS. NXDOMAIN Response returns a non-existent domain; Zero-IP Response returns 0.0.0.0 for A and :: for AAAA.'));
		o.modalonly = true;
		o.value('none', _('No Blocking'));
		o.value('nxdomain', _('NXDOMAIN Response'));
		o.value('zeroip', _('Zero-IP Response'));
		o.default = 'none';
		o.rmempty = false;
		o.cfgvalue = function(section_id) {
			var action = uci.get('updns', section_id, 'action');
			return isLocalAnswerAction(action) ? action : 'none';
		};
		o.forcewrite = true;
		o.write = function(section_id, formvalue) {
			if (formvalue !== 'none') {
				uci.set('updns', section_id, 'action', formvalue);
				return Promise.resolve();
			}

			var modal = getActiveRuleModal();
			var action = modal && modal.querySelector('.cbi-value[data-name="action"] select');
			uci.set('updns', section_id, 'action', action ? action.value : 'ipv4+ipv6');
			return Promise.resolve();
		};
		o = addDynamicMultiValueOption(s, 'upstreams', _('Then Query Upstream DNS'),
			_('Select the upstream servers used for matching domains (required). No upstream is needed when Block is set.'),
			function() {
				return listConfiguredUpstreams(localResolvers);
			}, dynamicOptionRefreshers);
		o.modalonly = true;
		requireValue(o, _('Select at least one upstream DNS.'), isNXDomainSelected);
		hideAndClearOptionForNXDomain(o, 'upstreams');
		o = s.option(form.Value, 'ecs', _('Attach ECS'),
			_('Optional. Enter an IPv4 or IPv6 subnet in CIDR notation (for example, 203.0.113.0/24 or 2001:db8::/32). Leave empty to omit ECS. The subnet is sent to the selected upstream DNS servers.'));
		o.modalonly = true;
		o.rmempty = true;
		// Validate the trimmed value; the raw cidr datatype would reject stray spaces.
		var cidrStub = {
			factory: validation,
			apply: function(type, value, args) {
				if (value != null)
					this.value = value;
				return validation.types[type].apply(this, args);
			},
			assert: function(condition) { return !!condition; }
		};
		o.validate = function(section_id, value) {
			value = value == null ? '' : String(value).trim();
			if (!value || isNXDomainSelected())
				return true;
			if (!cidrStub.apply('cidr', value))
				return _('Enter a valid IPv4 or IPv6 CIDR.');
			var parts = value.split('/');
			var address = parts[0];
			var words = address.indexOf(':') >= 0 ? validation.parseIPv6(address) : null;
			if (words && words.slice(0, 5).every(function(word) { return word === 0; }) && words[5] === 65535)
				return _('Enter a valid IPv4 or IPv6 CIDR, not an IPv4-mapped IPv6 address.');
			var ipv4 = address.slice(address.lastIndexOf(':') + 1);
			if ((parts[1] && parts[1].length > 1 && parts[1][0] === '0') ||
				(ipv4.indexOf('.') >= 0 && ipv4.split('.').some(function(part) { return part.length > 1 && part[0] === '0'; })))
				return _('Enter a valid IPv4 or IPv6 CIDR.');
			return true;
		};
		var ecsIsValid = o.isValid;
		o.isValid = function(section_id) {
			return isNXDomainSelected() || ecsIsValid.call(this, section_id);
		};
		// Tolerate surrounding whitespace by saving the trimmed value.
		o.write = function(section_id, formvalue) {
			var trimmed = formvalue == null ? '' : String(formvalue).trim();
			if (trimmed === '')
				uci.unset('updns', section_id, 'ecs');
			else
				uci.set('updns', section_id, 'ecs', trimmed);
			return Promise.resolve();
		};
		hideAndClearOptionForNXDomain(o, 'ecs');
		ipv4NFTOption = addMultiValueOption(s, 'ipv4_nftsets', _('Add IPv4 Results to NFT Sets'),
			_('Select system nftables sets that receive resolved IPv4 addresses.'),
			nftResult.ipv4Values);
		o = ipv4NFTOption;
		o.modalonly = true;
		hideAndClearOptionForNXDomain(o, 'ipv4_nftsets');
		ipv6NFTOption = addMultiValueOption(s, 'ipv6_nftsets', _('Add IPv6 Results to NFT Sets'),
			_('Select system nftables sets that receive resolved IPv6 addresses.'),
			nftResult.ipv6Values);
		o = ipv6NFTOption;
		o.modalonly = true;
		hideAndClearOptionForNXDomain(o, 'ipv6_nftsets');
		if (nftResult.error) {
			var nftError = _('Could not list system nftables sets: %s').format(String(nftResult.error));
			ipv4NFTOption.description = nftError;
			ipv6NFTOption.description = nftError;
		}
		o = s.option(form.Flag, 'add_upstream_ips', _('Add Upstream DNS IPs to NFT Sets'),
			_("Also add the selected upstream servers' IPv4 and IPv6 addresses to the corresponding sets. Hostnames are resolved at startup and refreshed every five minutes."));
		o.default = '0';
		o.rmempty = false;
		o.modalonly = true;
		hideAndClearOptionForNXDomain(o, 'add_upstream_ips');
		o = s.option(form.ListValue, 'action', _('And Return'),
			_('Choose which address records are returned to the client.'));
		o.value('ipv4+ipv6', _('IPv4 + IPv6'));
		o.value('ipv4only', _('IPv4 Only'));
		o.value('ipv6only', _('IPv6 Only'));
		o.default = 'ipv4+ipv6';
		o.modalonly = true;
		hideOptionForLocalAnswer(o);
		o.cfgvalue = function(section_id) {
			var action = uci.get('updns', section_id, 'action');
			return isLocalAnswerAction(action) || !action ? 'ipv4+ipv6' : action;
		};
		o.textvalue = function(section_id) {
			var action = uci.get('updns', section_id, 'action');
			if (action === 'nxdomain')
				return _('NXDOMAIN Response');
			if (action === 'zeroip')
				return _('Zero-IP Response');
			var idx = this.keylist.indexOf(action || 'ipv4+ipv6');
			return idx >= 0 ? this.vallist[idx] : action;
		};
		var writeAction = o.write;
		o.write = function(section_id, formvalue) {
			var modal = getActiveRuleModal();
			var block = modal && modal.querySelector('.cbi-value[data-name="block"] select');
			if (block && block.value !== 'none') {
				[ 'upstreams', 'ecs', 'ipv4_nftsets', 'ipv6_nftsets', 'add_upstream_ips' ]
					.forEach(function(key) {
						uci.unset('updns', section_id, key);
					});
				uci.set('updns', section_id, 'action', block.value);
				return Promise.resolve();
			}

			return writeAction.call(this, section_id, formvalue);
		};

		var handleRuleModalSave = s.handleModalSave;
		s.handleModalSave = function() {
			var modal = getActiveRuleModal();
			var nameWidget = modal && modal.querySelector('.cbi-value[data-name="name"] input');
			var block = modal &&
				modal.querySelector('.cbi-value[data-name="block"] select');
			var sectionID = nameWidget && nameWidget.id.split('.')[3];
			var clearIPOptions = block && block.value !== 'none';

			return Promise.resolve(handleRuleModalSave.apply(this, arguments)).then(function(result) {
				if (clearIPOptions && sectionID) {
					[ 'upstreams', 'ecs', 'ipv4_nftsets', 'ipv6_nftsets', 'add_upstream_ips' ]
						.forEach(function(key) {
							uci.unset('updns', sectionID, key);
						});
				}

				moveFallbackRuleToLast();
				refreshFallbackRuleControls(m.root);
				return result;
			});
		};
		var handleRuleRemove = s.handleRemove;
		s.handleRemove = function() {
			return Promise.resolve(handleRuleRemove.apply(this, arguments)).then(function(result) {
				moveFallbackRuleToLast();
				refreshFallbackRuleControls(m.root);
				return result;
			});
		};

		var renderContents = m.renderContents;
		m.renderContents = function() {
			var activeTab = this.root && this.root.querySelector('.cbi-tabmenu > li.cbi-tab');
			var activeTabName = activeTab && activeTab.getAttribute('data-tab');

			dynamicOptionRefreshers.forEach(function(refresh) {
				refresh();
			});

			return renderContents.apply(this, arguments).then(function(node) {
				arrangeTabbedMap(node, data, localResolvers);
				installDomainListToggle();
				updateFallbackDragHandles(node);
				updateRuntimeStatus(node);
				refreshDomainListRows(node);
				updateDomainListStatuses(node);

				if (!statusPollRegistered) {
					poll.add(function() {
						return updateRuntimeStatus(document.querySelector('.cbi-map'));
					}, 5);
					statusPollRegistered = true;
				}
				if (!domainListStatusPollRegistered) {
					poll.add(function() {
						return updateDomainListStatuses(document.querySelector('.cbi-map'));
					}, 10);
					domainListStatusPollRegistered = true;
				}

				if (activeTabName) {
					var tabs = node.querySelectorAll('.cbi-tabmenu > li[data-tab]');
					Array.from(tabs).some(function(tab) {
						if (tab.getAttribute('data-tab') !== activeTabName)
							return false;

						var link = tab.querySelector('a');
						if (link)
							link.click();
						return true;
					});
				}

				return node;
			});
		};
		var cloneRuleOptions = s.cloneOptions;
		s.cloneOptions = function(source, destination) {
			if (source === this) {
				dynamicOptionRefreshers.forEach(function(refresh) {
					refresh();
				});
			}
			return cloneRuleOptions.call(this, source, destination);
		};
		return m.render();
	}
});
