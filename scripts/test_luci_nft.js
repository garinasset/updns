'use strict';

const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const test = require('node:test');

const source = fs.readFileSync(path.join(__dirname,
	'../openwrt/luci-app-updns/root/www/luci-static/resources/view/updns/config.js'), 'utf8');
const prefix = source.split('return view.extend({')[0];
const listNFTSets = new Function('rpc', '_', prefix + '\nreturn listNFTSets;')(
	{ declare: () => {} }, value => value);

test('lists only IPv4 and IPv6 JSON sets, deduplicated and sorted', () => {
	const result = listNFTSets({ code: 0, stdout: JSON.stringify({ nftables: [
		{ metainfo: { json_schema_version: 1 } },
		{ set: { family: 'inet', table: 'fw4', name: 'z', type: 'ipv4_addr' } },
		{ set: { family: 'inet', table: 'fw4', name: 'a', type: 'ipv4_addr' } },
		{ set: { family: 'ip6', table: 'filter', name: 'v6', type: 'ipv6_addr' } },
		{ set: { family: 'inet', table: 'fw4', name: 'a', type: 'ipv4_addr' } },
		{ set: { family: 'inet', table: 'fw4', name: 'ports', type: 'inet_service' } },
		{ map: { family: 'inet', table: 'fw4', name: 'map', type: 'ipv4_addr' } }
	] }) });
	assert.equal(result.error, null);
	assert.deepEqual(result.ipv4Values.map(item => item.value), [ 'inet/fw4/a', 'inet/fw4/z' ]);
	assert.deepEqual(result.ipv6Values.map(item => item.value), [ 'ip6/filter/v6' ]);
	assert.equal(result.values.length, 3);
});

test('reports command errors and invalid JSON instead of displaying an empty set list', () => {
	assert.equal(listNFTSets({ code: 1, stderr: 'permission denied' }).error, 'permission denied');
	assert.ok(listNFTSets({ error: new Error('RPC failed') }).error);
	for (const stdout of [ '{', '{}', '{"nftables":[{"set":{"name":"x"}}]}' ])
		assert.ok(listNFTSets({ code: 0, stdout }).error);
	assert.equal(listNFTSets({ code: 0, stdout: '{"nftables":[]}' }).error, null);
});

test('page requests terse JSON with the matching rpcd permission', async () => {
	let command;
	const page = new Function('rpc', '_', 'view', 'uci', 'fs', source)(
		{ declare: () => () => Promise.resolve('') },
		value => value,
		{ extend: definition => definition },
		{ load: () => Promise.resolve(), get: () => null },
		{ exec: (program, args) => {
			command = [ program, ...args ].join(' ');
			return Promise.resolve({ code: 0, stdout: '{"nftables":[]}' });
		} });
	await page.load();
	const acl = JSON.parse(fs.readFileSync(path.join(__dirname,
		'../openwrt/luci-app-updns/root/usr/share/rpcd/acl.d/luci-app-updns.json'), 'utf8'));
	assert.equal(command, '/usr/sbin/nft -j -t list sets');
	assert.deepEqual(acl['luci-app-updns'].read.file[command], [ 'exec' ]);
});
