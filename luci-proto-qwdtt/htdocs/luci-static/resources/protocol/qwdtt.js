// SPDX-License-Identifier: GPL-3.0-or-later
'use strict';
'require form';
'require network';
'require rpc';
'require uci';
'require ui';

/* The qWDTT protocol class. A tunnel is a section of /etc/config/network with
   option proto 'qwdtt', so it is created, edited, started and stopped from
   Network -> Interfaces with the standard controls, and this file only has to
   describe the fields the protocol handler reads.

   What needs code is the hash list: the client accepts a full VK call link and
   reduces it to a hash itself (ParseHashes over the -vk flag), so storing a
   link would work -- but it would leave a link in the config and make the count
   on the status page misleading. Links are therefore reduced here, on save.

   That reduction is a translation of ParseHashes and normalizeVKJoinHash from
   the client's client/group.go, which is why this file is GPL-3.0-or-later and
   cannot be relicensed by one contributor alone: group.go carries no SPDX
   header of its own, inherits its repository's GPL-3.0, and has more than one
   author. Keeping the two in step also matters behaviourally -- if the
   client's rule changes, this must follow. */

/* ---- hash handling -------------------------------------------------------
   Ports of normalizeVKJoinHash and ParseHashes from the client's group.go. */

function trimChars(s, chars) {
	var start = 0, end = s.length;
	while (start < end && chars.indexOf(s.charAt(start)) !== -1)
		start++;
	while (end > start && chars.indexOf(s.charAt(end - 1)) !== -1)
		end--;
	return s.slice(start, end);
}

function firstIndexOfAny(s, chars) {
	var best = -1;
	for (var i = 0; i < chars.length; i++) {
		var at = s.indexOf(chars.charAt(i));
		if (at !== -1 && (best === -1 || at < best))
			best = at;
	}
	return best;
}

/* A full VK join link reduces to its trailing token; the "j-" such links carry
   is PART of the hash and is deliberately not stripped. A URL that is not a
   join link is rejected outright, exactly as the client does. */
function normalizeVKJoinHash(input) {
	var s = trimChars(String(input == null ? '' : input).trim(), '<>"\'');
	if (!s)
		return '';

	var lower = s.toLowerCase();
	var marker = '/call/join/';
	var idx = lower.indexOf(marker);

	if (idx >= 0)
		s = s.slice(idx + marker.length);
	else if (lower.indexOf('http://') === 0 ||
	         lower.indexOf('https://') === 0)
		return '';

	var cut = firstIndexOfAny(s, '?#/');
	if (cut !== -1)
		s = s.slice(0, cut);

	return trimChars(s.trim(), '/');
}

/* The client splits on comma, semicolon, whitespace and newlines, then
   deduplicates. One pasted field may therefore expand into several hashes. */
function splitHashTokens(raw) {
	var seps = ',;\n\r\t ';
	var out = [], cur = '';
	for (var i = 0; i < raw.length; i++) {
		var ch = raw.charAt(i);
		if (seps.indexOf(ch) !== -1) {
			if (cur)
				out.push(cur);
			cur = '';
		}
		else {
			cur += ch;
		}
	}
	if (cur)
		out.push(cur);
	return out;
}

/* Every hash VK has issued so far is 43 characters from the base64url
   alphabet -- unpadded base64 of a 32-byte token. The CLIENT enforces nothing
   of the sort: it only refuses an empty list. So this is a check against
   typos and truncated pastes, not a mirror of a rule the daemon applies, and
   the field description says as much so a future format change is
   diagnosable rather than mysterious. */
var HASH_LEN = 43;
var B64URL = 'ABCDEFGHIJKLMNOPQRSTUVWXYZ' +
             'abcdefghijklmnopqrstuvwxyz' + '0123456789-_';

/* ---- how many workers a tunnel may ask for -------------------------------
   The client starts them in groups of workersPerGroup and caps them at 108 in
   main.go. On VK Teams each group is a guest and a call of the client's own;
   the page holds that to 54, six guests, as the Android client does.

   On VK call links the ceiling is VK's rather than the client's, and the
   client does not apply it: one call sustains three groups before the relay
   quota starts refusing allocations with error 486, so the real limit is 27
   per hash and more hashes are what buys more workers. The Android client of
   this protocol computes it the same way, in SettingsStore.maxAnonymousWorkers.

   With a VK session cookie every worker is a session of the one account, and
   VK gives an account about 20 of them per call: 18 per hash, in any count. */

var WORKERS_PER_GROUP = 9;
var GROUPS_PER_HASH = 3;
var MAX_HASHES = 4;
var TEAMS_MAX_WORKERS = 54;
var SESSION_WORKERS_PER_HASH = 18;

function workersPerHash(session) {
	return session ? SESSION_WORKERS_PER_HASH : WORKERS_PER_GROUP * GROUPS_PER_HASH;
}

function workerCeiling(hashCount, session) {
	return Math.min(Math.max(hashCount, 1), MAX_HASHES) * workersPerHash(session);
}

/* The form's choice before Save, the saved one otherwise. */
function vkAuth(section, section_id) {
	return section.formvalue(section_id, 'vk_auth') ||
		uci.get('network', section_id, 'vk_auth') || 'teams';
}

/* ---- descriptions --------------------------------------------------------
   A field left alone is written nowhere, so the page cannot show what it will
   run with: the value is whatever the protocol handler falls back to, and that
   is only visible by reading the handler. Saying it first, in the same words
   every time, is what lets a reader scan the tab for what has been changed and
   put a field back.

   The value is not translated when it is a literal the operator would type, and
   is when the control shows it translated - the reader is matching this against
   what is in front of them, not against the config file. */
function withDefault(value, text) {
	return '%s %s'.format(_('Default: %s.').format(value), text);
}

/* null when the hash looks right, otherwise why not. */
function hashProblem(h) {
	if (!h)
		return _('not a VK call link or a hash');
	if (h.length !== HASH_LEN)
		return _('expected %d characters, got %d').format(HASH_LEN, h.length);
	for (var i = 0; i < h.length; i++)
		if (B64URL.indexOf(h.charAt(i)) === -1)
			return _('unexpected character "%s"').format(h.charAt(i));
	return null;
}

function parseHashes(entries) {
	var seen = {}, out = [];
	entries.forEach(function(entry) {
		splitHashTokens(String(entry == null ? '' : entry)).forEach(function(token) {
			var h = normalizeVKJoinHash(token);
			if (h && !seen[h]) {
				seen[h] = true;
				out.push(h);
			}
		});
	});
	return out;
}

/* ---- routing -------------------------------------------------------------
   The tunnel needs a routing table of its own, and that is not a preference.
   The client reaches its VK TURN relays over the WAN, so a default route into
   the tunnel in the main table would send the tunnel's own transport through
   the tunnel; the protocol handler refuses to come up rather than take the
   router's WAN down that way. The field for it belongs to the interface editor,
   so all this file can do is choose the number - see renderFormOptions.

   What decides which traffic enters the table is an ordinary `config rule`.
   It is not a qWDTT option -- it is written here because every value it needs
   is known here, and it is then editable on Network -> Routing like any
   other. */

function tableOf(section_id) {
	return uci.get('network', section_id, 'ip4table') || '';
}

/* ---- the two shapes a tunnel comes in ------------------------------------
   Kept in step with QWDTT_PEER_PORT_* and proto_qwdtt_setup in the protocol
   handler, which is what actually applies them. */
var PEER_PORT = { rawtun: '56003', wireguard: '56000' };
var RELAY_PORT = '9000';

function modeOf(section_id) {
	return uci.get('network', section_id, 'mode') || 'rawtun';
}

/* The lowest table nothing else has claimed. 51820 is where the client's own
   default sat, so a router with one tunnel keeps the number it already had. */
function freeTable() {
	var used = {};

	uci.sections('network', 'interface', function(section) {
		var table = section.ip4table;
		if (table)
			used[table] = true;
	});

	for (var table = 51820; table < 52820; table++)
		if (!used[String(table)])
			return String(table);

	return '51820';
}

/* netifd writes rules of its own for an interface that has an ip4table, and
   the first of them lands here. It is the one number this must not hand out:
   two rules at one priority are ordered by whichever the kernel was given
   first, and nothing in the configuration says which that is. */
var NETIFD_RULE_PRIORITY = 10000;

/* Below every rule that exists, so a tunnel added second is consulted first.
   The one added first is usually the catch-all, and a rule that matches
   everything has to be asked last or the others never see a packet. */
function freePriority() {
	var lowest = null;

	uci.sections('network', 'rule', function(section) {
		var priority = parseInt(section.priority, 10);
		if (!isNaN(priority) && (lowest == null || priority < lowest))
			lowest = priority;
	});

	var next = (lowest == null) ? NETIFD_RULE_PRIORITY : lowest - 1;
	if (next == NETIFD_RULE_PRIORITY)
		next -= 1;

	return String(Math.max(1, next));
}

/* Everything but the table is written once, at creation. The description sends
   the reader to Network -> Routing to narrow this to one client or one
   destination, and a value re-asserted on every save would quietly undo that
   the next time anyone opened the interface. The table is not theirs to keep:
   it is whichever one the interface uses, and a rule left on the old number
   looks up an empty table. */
function addLanRule(section_id, table) {
	var rule = section_id + '_rule';

	if (uci.get('network', rule) == null) {
		uci.add('network', 'rule', rule);
		uci.set('network', rule, 'in', 'lan');
		uci.set('network', rule, 'priority', freePriority());
	}
	uci.set('network', rule, 'lookup', table);
}

/* Only what is there. Removing a section that does not exist still marks the
   map as changed, which would show an unsaved change on every visit to a
   tunnel that never had it. */
function dropSection(name) {
	if (uci.get('network', name) != null)
		uci.remove('network', name);
}

/* ---- what the interface says when it will not come up --------------------
   netifd carries a code, and Network -> Interfaces prints "Unknown error
   (CODE)" for anything it has not been told about. The first six are the
   protocol handler refusing a configuration it can read; the rest are the
   client reporting an answer from the server that reconnecting will not
   change. Both reach the same place, which is the one the operator is looking
   at when a tunnel is down. */
[
	[ 'MISSING_PEER_HOST',      _('No server address is set') ],
	[ 'MISSING_HASH',           _('No VK call hash is set') ],
	[ 'MISSING_PASSWORD',       _('No connection password is set') ],
	[ 'NAME_TOO_LONG',          _('Interface name longer than 15 characters (the device name limit)') ],
	[ 'MISSING_IP4TABLE',       _('No routing table (ip4table) set; the tunnel needs its own') ],
	[ 'MISSING_DEVICE_ID',      _('No device ID is set') ],
	[ 'INVALID_MODE',           _('Mode must be either rawtun or wireguard') ],
	[ 'NO_RELAY_DEVICE',        _('The placeholder device for this tunnel could not be created') ],
	[ 'DUPLICATE_DEVICE_ID',    _('Another qWDTT interface already uses this device ID') ],
	[ 'DUPLICATE_LISTEN_PORT',  _('Another qWDTT tunnel already uses this local endpoint port') ],
	[ 'UNREADABLE_CONFIG_FILE', _('The client config file set here cannot be read') ],
	[ 'QWDTT_LISTEN_FAILED',    _('The relay could not open its local endpoint') ],
	[ 'QWDTT_WRONG_PASSWORD',   _('The server rejected the connection password') ],
	[ 'QWDTT_PASSWORD_EXPIRED', _('The connection password has expired') ],
	[ 'QWDTT_DEVICE_MISMATCH',  _('Password is bound to another device ID: use a separate one') ],
	[ 'QWDTT_AUTH_FAILED',      _('The server refused this tunnel: check password and device ID') ],
	[ 'QWDTT_HASH_DEAD',        _('The VK call behind this hash is closed. Replace the hash.') ],
	[ 'QWDTT_CALL_LOGIN_REQUIRED', _('VK lets only logged-in users into this call: use VK Teams or a cookie') ],
	[ 'QWDTT_VK_LOGIN_REJECTED', _('VK no longer accepts the session cookie: log in again and replace it') ],
	/* The one refusal the server cannot state. Every packet is sealed with a
	   key derived from the connection password, so a wrong one leaves the
	   server unable to read the request at all: it has nothing to refuse and
	   says nothing back. That is also what an unreachable server sounds like,
	   and the client cannot tell them apart, so all three are named.

	   Every message here is one line in the status box on Network ->
	   Interfaces, which wraps past about seventy characters into something
	   nobody reads. tests/options.js holds them to that. */
	[ 'QWDTT_NO_CONFIG',        _('The server did not answer: check the address, port and password') ]
].forEach(function(e) {
	network.registerErrorCode(e[0], e[1]);
});

/* ---- import from a server link -------------------------------------------
   A field rather than a dialog, for the reason tests/options.js gives. */

var callParseLink = rpc.declare({
	object: 'luci.qwdtt',
	method: 'parseLink',
	params: [ 'link', 'mode', 'no_dtls' ]
});

function importField(section, section_id) {
	function current(name) {
		var v = section.formvalue(section_id, name);
		return v != null ? v : uci.get('network', section_id, name);
	}

	function put(name, value) {
		var widget = section.getUIElement(section_id, name);
		widget.setValue(value);
		widget.triggerValidation();
	}

	function say(text, warning) {
		L.dom.content(status, text ? E('span', warning ? { 'style': 'color:#c62828' } : {}, [ text ]) : []);
	}

	var link = E('textarea', {
		'class': 'cbi-input-textarea',
		'rows': 4,
		'style': 'width:100%',
		'placeholder': 'qwdtt://… wdtt://…'
	});
	var button = E('button', { 'type': 'button', 'class': 'btn cbi-button-action',
		'disabled': true }, [ _('Import from link …') ]);
	var status = E('div');

	/* What the link is read with: the form's mode decides the server port. */
	function inputs() {
		var wireguard = current('mode') == 'wireguard';
		return [ link.value.trim(), wireguard ? 'wireguard' : 'rawtun',
			wireguard && current('no_dtls') == '1' ];
	}

	/* Null when the link cannot be read, with the reason shown. */
	function parse() {
		var asked = inputs();

		if (!asked[0]) {
			say('');
			return Promise.resolve(null);
		}
		return callParseLink(asked[0], asked[1], asked[2]).then(function(res) {
			if (inputs().join() != asked.join())
				return null;
			if (!res || !res.settings) {
				var err = (res && res.error) || '';
				say(err.indexOf('parse-link') != -1
					? _('The installed qwdtt-client cannot read links; upgrade it.')
					: _('Not a link this can read: %s').format(err), true);
				return null;
			}
			say('');
			return res;
		}).catch(function(e) {
			say(e.message, true);
			return null;
		});
	}

	function check() {
		return parse().then(function(res) {
			button.disabled = !res;
		});
	}

	function fill() {
		return parse().then(function(res) {
			if (!res)
				return;

			var s = res.settings;
			put('peer_host', s.peer_host);
			put('peer_port', s.peer_port || '');
			if (current('mode') == 'wireguard' && s.listen_port)
				put('listen_port', s.listen_port);
			put('password', s.password);
			if (s.hashes.length)
				put('hash', parseHashes([].concat(current('hash') || []).concat(s.hashes)));
			section.map.checkDepends();

			link.value = '';
			button.disabled = true;
			say((s.warnings || []).indexOf('admin_port') != -1
				? _('The link names port 56002: links made on the admin screen of the app put the admin API port there, not a tunnel port. The default %s is used.')
					.format(PEER_PORT.wireguard)
				: '', true);
		});
	}

	link.addEventListener('input', check);
	button.addEventListener('click', fill);

	return E('div', [ link, E('div', { 'style': 'margin-top:4px' }, [ button ]), status ]);
}

/* ---- the VK account behind a session cookie ----------------------------
   Asked of VK by the client on the router, with the cookie in the form
   rather than the saved one, so a pasted cookie is judged before Save. */

var callVKSession = rpc.declare({
	object: 'luci.qwdtt',
	method: 'vkSession',
	params: [ 'cookie', 'action', 'go_dns' ]
});

function askVK(section, section_id, cookie, action) {
	var dns = section.formvalue(section_id, 'go_dns');
	if (dns == null)
		dns = uci.get('network', section_id, 'go_dns');

	return callVKSession(cookie, action, dns || '').catch(function(e) {
		return { error: e.message };
	});
}

/* One header line: a line break pasted into the box would break the request
   the cookie is sent in. */
function oneLine(cookie) {
	return String(cookie || '').replace(/\s*\n\s*/g, ' ').trim();
}

function formCookie(section, section_id) {
	var v = section.formvalue(section_id, 'vk_cookie');
	return oneLine(v != null ? v : uci.get('network', section_id, 'vk_cookie'));
}

function vkNote(text, color) {
	return E('div', { 'style': 'margin-top:4px' + (color ? ';color:' + color : '') }, [ text ]);
}

function cookieState(res) {
	if (res && res.active)
		return vkNote('✔ ' + _('VK cookies are active'), '#2e7d32');
	if (res && res.active === false)
		return vkNote('✖ ' + _('VK cookies are not active'), '#c62828');
	return vkNote(_('Could not ask VK about the cookies: %s').format((res && res.error) || '?'), '#c62828');
}

function cookieStatus(section, section_id, node, saved) {
	var widget = L.dom.findClassInstance(node);
	var status = E('div');
	var asked;

	function check(cookie) {
		cookie = oneLine(cookie);
		asked = cookie;
		if (!cookie) {
			L.dom.content(status, cookieState({ active: false }));
			return;
		}
		L.dom.content(status, vkNote(_('Checking the VK cookies…')));
		askVK(section, section_id, cookie, 'check').then(function(res) {
			if (asked == cookie)
				L.dom.content(status, cookieState(res));
		});
	}

	node.addEventListener('widget-change', function() { check(widget.getValue()); });
	check(saved);
	return E('div', [ node, status ]);
}

function newCallButton(section, section_id, widget) {
	var status = E('div');
	var button = E('button', { 'type': 'button', 'class': 'btn cbi-button-action' },
		[ _('Create a VK call') ]);

	button.addEventListener('click', function() {
		button.disabled = true;
		L.dom.content(status, vkNote(_('Creating a VK call…')));
		askVK(section, section_id, formCookie(section, section_id), 'new-call').then(function(res) {
			button.disabled = false;
			if (res && res.error) {
				/* VK's answer to calls started too often: it passes in a minute. */
				L.dom.content(status, vkNote(/error_code=10\b/.test(res.error)
					? _('VK creates calls only so often: try again in a minute')
					: _('VK did not create a call: %s').format(res.error), '#c62828'));
				return;
			}
			if (!res || !res.hash) {
				L.dom.content(status, cookieState(res));
				return;
			}
			widget.setValue(parseHashes([].concat(widget.getValue() || []).concat(res.hash)));
			widget.triggerValidation();
			L.dom.content(status, '');
		});
	});

	return E('div', { 'style': 'margin-top:4px' }, [ button, status ]);
}

return network.registerProtocol('qwdtt', {
	getI18n: function() {
		return _('qWDTT');
	},

	getIfname: function() {
		return this._ubus('l3_device') || this.sid;
	},

	getOpkgPackage: function() {
		return 'qwdtt-client';
	},

	getIcon: function() {
		return L.resource('icons/tunnel%s.png').format(this.isUp() ? '' : '_disabled');
	},

	isFloating: function() {
		return true;
	},

	isVirtual: function() {
		return true;
	},

	getDevices: function() {
		return null;
	},

	containsDevice: function(ifname) {
		return (network.getIfnameOf(ifname) == this.getIfname());
	},

	/* Deleting the interface has to take the rule with it. It is a separate
	   section, so nothing else removes it, and a rule left behind looks up a
	   table this tunnel no longer fills. */
	deleteConfiguration: function() {
		dropSection(this.sid + '_rule');
	},

	renderFormOptions: function(s) {
		var o;

		/* Everything this protocol adds goes on one tab of its own. The
		   interface editor's own tabs are declared before this runs, so it
		   lands last, after DHCP Server. */
		/* Only once. The interface editor can call this a second time against
		   a section that already carries the tab - open one qWDTT interface,
		   close it, open another - and form.js answers a repeat declaration
		   by throwing "Tab already declared", which reaches the operator as
		   an unspecified error and an editor that will not open. The stock
		   wireguard protocol wraps the same call in a bare try; asking
		   whether the tab is there says what is going on and still lets a
		   real error through. */
		if (!s.tabs || !s.tabs['qwdtt'])
			s.tab('qwdtt', _('qWDTT'));

		/* The section name is the TUN device the client creates, so it has to
		   be a name the kernel takes. Nothing else in the editor says so, and
		   the protocol handler's refusal arrives only after Save & Apply. In
		   WireGuard mode it is the placeholder device instead, and the kernel
		   takes fifteen characters for that too. */
		if (s.section.length > 15)
			s.description = _('This interface name is longer than 15 characters, so the tunnel cannot come up: the name is also the TUN device, and the kernel takes 15.');

		/* ip4table is netifd's own option and the editor adds its field for it
		   after this function returns - through replaceOption, which finds an
		   option by name anywhere in the section and rebuilds it on Advanced
		   Settings. An option declared here is therefore thrown away, default
		   and all, which is how a tunnel came to be created with no table and
		   refused for the want of one. The value is seeded instead, as a
		   staged change the editor shows like any other. */
		if (!uci.get('network', s.section, 'ip4table')) {
			var seeded = freeTable();

			uci.set('network', s.section, 'ip4table', seeded);
			/* This visit is the only one at which a tunnel is known to have no
			   routing yet, so it is where the LAN rule starts on - one click
			   off. Not for a wireguard-mode tunnel, which carries nothing: a
			   rule at its table would send the LAN at a table that routes
			   nowhere. The table is still seeded, being inert there and wanted
			   the moment it becomes rawtun. */
			if (uci.get('network', s.section, 'mode') != 'wireguard')
				addLanRule(s.section, seeded);
		}

		o = s.taboption('qwdtt', form.DummyValue, '_import', _('qWDTT-link'),
			_('Imports a profile from a qwdtt:// or wdtt:// link.'));
		o.renderWidget = function(section_id) {
			return importField(this.section, section_id);
		};

		/* Ahead of the settings, because it decides what the rest of the tab means: in
		   WireGuard mode this interface has no device, no address and no
		   routes, so the routing flags below go away with it. */
		o = s.taboption('qwdtt', form.ListValue, 'mode', _('Mode'),
			_('Default: %s.').format('RAW'));
		o.value('rawtun', 'RAW');
		o.value('wireguard', 'WireGuard');
		o.default = 'rawtun';

		/* The rule below is declared with depends('mode', 'rawtun'), and going
		   inactive is not enough to take it away: an inactive option is only
		   removed when it has rmempty, which it clears on purpose. So the switch
		   does it, here, where the rule is known to have stopped describing
		   anything - it points at a table this tunnel no longer fills. Declared
		   before it, so its own write cannot put it back. */
		o.write = function(section_id, value) {
			if (value == 'wireguard')
				dropSection(section_id + '_rule');
			return form.ListValue.prototype.write.apply(this, arguments);
		};

		/* host(1) rather than host(): the protocol handler builds the client's
		   -peer as host:port with no brackets, so an IPv6 literal would not
		   survive the concatenation. */
		o = s.taboption('qwdtt', form.Value, 'peer_host', _('Peer host'),
			_('Server hostname or IPv4 address.'));
		o.datatype = 'host(1)';
		o.rmempty = false;

		/* No placeholder, unlike every other field here: the default is not one
		   value but one per mode, and a box showing the other mode's port would
		   be worse than a box showing none. */
		o = s.taboption('qwdtt', form.Value, 'peer_port', _('Peer port'),
			_('Server UDP port. Default: %s for rawtun, %s for wireguard.')
				.format(PEER_PORT.rawtun, PEER_PORT.wireguard));
		o.datatype = 'port';

		o = s.taboption('qwdtt', form.Value, 'listen_port', _('Local endpoint port'),
			withDefault(RELAY_PORT, _('UDP port on 127.0.0.1 that the WireGuard peer points at. One per tunnel.')));
		o.datatype = 'port';
		o.placeholder = RELAY_PORT;
		o.depends('mode', 'wireguard');

		o = s.taboption('qwdtt', form.Value, 'device_id', _('Device ID'),
			_('Must be unique per tunnel. If shared, the server disconnects those tunnels in turn.'));
		o.rmempty = false;

		/* ---- routing ------------------------------------------------------ */

		o = s.taboption('qwdtt', form.Value, 'password', _('Password'),
			_('Connection password, as set on the server.'));
		o.password = true;
		o.rmempty = false;
		/* qwdtt.migrate leaves the password in config_file, where the handler
		   reads it: such a tunnel saves with the field empty. */
		o.renderWidget = function(section_id) {
			var file = uci.get('network', section_id, 'config_file');

			this.optional = !!file;
			this.placeholder = file ? _('From %s').format(file) : null;
			return form.Value.prototype.renderWidget.apply(this, arguments);
		};
		o.parse = function(section_id) {
			this.optional = !!uci.get('network', section_id, 'config_file');
			return form.Value.prototype.parse.apply(this, arguments);
		};

		o = s.taboption('qwdtt', form.ListValue, 'vk_auth', _('VK access'),
			withDefault(_('VK Teams'), _('Where the TURN relays come from. On VK Teams the client starts calls of its own as a guest and needs no hash.')));
		o.value('teams', _('VK Teams'));
		o.value('anonymous', _('VK call links'));
		o.default = 'teams';
		o.widget = 'radio';

		/* Kept while hidden, so that switching to VK Teams and back loses
		   neither. */
		o = s.taboption('qwdtt', form.TextValue, 'vk_cookie', _('VK session cookie'),
			_('VK cookies for non-anonymous calls, which a browser logged in to VK sends to login.vk.ru (they can be copied from the requests in the browser DevTools).'));
		o.depends('vk_auth', 'anonymous');
		o.retain = true;
		o.rows = 3;
		o.wrap = true;
		o.write = function(section_id, value) {
			return form.TextValue.prototype.write.call(this, section_id, oneLine(value));
		};
		o.renderWidget = function(section_id, option_index, cfgvalue) {
			return cookieStatus(this.section, section_id,
				form.TextValue.prototype.renderWidget.apply(this, arguments), cfgvalue);
		};

		o = s.taboption('qwdtt', form.DynamicList, 'hash', _('Hashes'),
			_('A %d-character hash or a VK call link. At least one is required.').format(HASH_LEN));
		o.depends('vk_auth', 'anonymous');
		o.retain = true;

		/* DynamicList passes `optional: this.optional || this.rmempty` to its
		   widget, so clearing rmempty is what routes an empty list through
		   LuCI's own "non-empty value" rejection rather than a check of our
		   own. */
		o.rmempty = false;

		/* Judged per field. A link passes because it reduces to a valid hash,
		   which is what the client would do with it anyway. */
		o.validate = function(section_id, value) {
			if (value == null || value === '')
				return true;
			return hashProblem(normalizeVKJoinHash(value)) || true;
		};

		/* Normalise on the way to UCI so a pasted link is stored as the hash
		   it denotes and duplicates collapse. */
		o.write = function(section_id, formvalue) {
			var list = Array.isArray(formvalue) ? formvalue
			         : (formvalue ? [ formvalue ] : []);
			return form.DynamicList.prototype.write.call(this, section_id,
				parseHashes(list));
		};

		o.placeholder = _('Hash or VK call link');

		/* The stock widget, but a pasted link goes into the list as the hash it
		   denotes rather than waiting for the save to be reduced. */
		o.renderWidget = function(section_id, option_index, cfgvalue) {
			var node = form.DynamicList.prototype.renderWidget.apply(this, arguments);
			var widget = L.dom.findClassInstance(node);
			var addItem = widget.addItem;

			widget.addItem = function(dl, value, text, flash) {
				return addItem.call(this, dl, normalizeVKJoinHash(value), text, flash);
			};
			return E('div', [ node, newCallButton(this.section, section_id, widget) ]);
		};

		o = s.taboption('qwdtt', form.Value, 'workers', _('Workers'),
			withDefault(String(WORKERS_PER_GROUP),
				_('On VK Teams: a multiple of %d, up to %d.')
					.format(WORKERS_PER_GROUP, TEAMS_MAX_WORKERS) + ' ' +
				_('On VK call links: a multiple of %d, up to %d per hash.')
					.format(WORKERS_PER_GROUP, WORKERS_PER_GROUP * GROUPS_PER_HASH) + ' ' +
				_('With a VK session cookie: any number up to %d per hash.')
					.format(SESSION_WORKERS_PER_HASH)));
		o.datatype = 'uinteger';
		o.default = String(WORKERS_PER_GROUP);

		/* The client silently rounds a value it cannot use down to a group and
		   caps it, so a tunnel asked for 200 quietly runs 108 and one asked for
		   10 quietly runs 9. Refusing here is what makes the number on the page
		   the number the tunnel runs. */
		o.validate = function(section_id, value) {
			var hashes, limit, n, session;

			if (value == null || value === '')
				return true;

			n = parseInt(value, 10);
			if (isNaN(n) || n < 1)
				return _('At least one worker is needed.');

			if (vkAuth(this.section, section_id) == 'teams') {
				if (n % WORKERS_PER_GROUP != 0)
					return _('Workers are started in groups of %d, so this has to be a multiple of %d.')
						.format(WORKERS_PER_GROUP, WORKERS_PER_GROUP);
				return n <= TEAMS_MAX_WORKERS ? true
					: _('VK Teams sustains at most %d workers.').format(TEAMS_MAX_WORKERS);
			}

			hashes = this.section.formvalue(section_id, 'hash');
			/* Undefined when the hash widget has not been instantiated: the
			   ceiling was then taken from one hash and a tunnel whose saved
			   list allows more was refused. Fall back to what is saved. */
			if (hashes == null)
				hashes = uci.get('network', section_id, 'hash');
			hashes = parseHashes(Array.isArray(hashes) ? hashes : [ hashes ]);
			session = formCookie(this.section, section_id) != '';
			limit = workerCeiling(hashes.length, session);

			if (!session && n % WORKERS_PER_GROUP != 0)
				return _('Workers are started in groups of %d, so this has to be a multiple of %d.')
					.format(WORKERS_PER_GROUP, WORKERS_PER_GROUP);

			if (n > limit)
				return _('%d hash(es) sustain %d workers. Add a hash for %d more, up to %d of them.')
					.format(Math.max(hashes.length, 1), limit,
						workersPerHash(session), MAX_HASHES);

			return true;
		};

		/* Paced per session rather than per relay or in total, because the
		   session is what VK allocates and meters: several sessions share one
		   relay address, so a per-address limit would describe nothing VK
		   sees. */
		o = s.taboption('qwdtt', form.Value, 'rate_down', _('Download speed limit (per session)'),
			withDefault(_('none'), _('Kbit/s each session may receive from its VK relay.')));
		o.datatype = 'uinteger';
		o.placeholder = _('none');

		o = s.taboption('qwdtt', form.Value, 'rate_up', _('Upload speed limit (per session)'),
			withDefault(_('none'), _('Kbit/s each session may send to its VK relay.')));
		o.datatype = 'uinteger';
		o.placeholder = _('none');

		/* Every default below is the one the protocol handler falls back to,
		   so a new tunnel opens showing what it will actually run with instead
		   of a row of empty fields. LuCI writes nothing for a field still equal
		   to its default, which is what keeps the section free of options the
		   handler would have supplied anyway. */

		o = s.taboption('qwdtt', form.Value, 'go_dns', _('DNS for VK'),
			withDefault('yandex', _('Resolver for VK: yandex, cloudflare, google, their doh- variants, custom:IP, doh:URL.')));
		o.default = 'yandex';

		o = s.taboption('qwdtt', form.ListValue, 'obfs', _('Obfuscation'),
			withDefault(_('audio'), _('What the tunnel is disguised as inside the VK call.')));
		o.value('audio', _('audio'));
		o.value('video', _('video'));
		o.default = 'audio';

		o = s.taboption('qwdtt', form.ListValue, 'captcha_mode', _('Captcha mode'),
			withDefault('auto', _('How a VK captcha is answered. auto tries the built-in solver and falls back.')));
		o.value('auto', 'auto');
		o.value('rjs', 'rjs');
		o.value('wv', 'wv');
		o.default = 'auto';

		/* Account mode and vk_creds_file are not offered here. Account mode
		   wants a supervising process to hand it fresh TURN credentials over
		   stdin every few minutes - the phone app is one, a router is not - and
		   the credentials a file can carry are dropped nine minutes after the
		   client reads them, after which every worker waits five minutes for an
		   answer that is not coming. The protocol handler still passes both, so
		   a router that has something to feed it can set them with uci; saving
		   such a tunnel here turns it into the VK access chosen above. */

		o = s.taboption('qwdtt', form.ListValue, 'vk_anon_path', _('Anonymous path'),
			withDefault('vkcalls', _('Which VK endpoint an anonymous join goes through.')));
		o.value('vkcalls', 'vkcalls');
		o.value('legacy', 'legacy');
		o.default = 'vkcalls';

		/* The port matters as much as the flag and is easy to miss: -listen-direct
		   is a listener of its own, not the same one without DTLS, so a tunnel
		   left on the default port meets a listener that will not answer it and
		   reports the timeout as a password problem. */
		o = s.taboption('qwdtt', form.Flag, 'no_dtls', _('Disable DTLS'),
			withDefault(_('off'), _('Direct mode without DTLS. Needs a -listen-direct server; set Peer port to its port.')));

		o = s.taboption('qwdtt', form.Flag, 'turn_tcp', _('TURN over TCP'),
			withDefault(_('off'), _('Reach the TURN relay over TCP. Helps where UDP is throttled, e.g. Rostelecom.')));

		/* Last on the tab: it is the only setting here that writes a section of
		   its own rather than a value. RAW-IP only, and not merely as tidiness:
		   a WireGuard-mode interface adds no route of its own, so a rule
		   steering the LAN at its table would find nothing there. Going inactive
		   is what removes the rule, which is also how switching an existing
		   tunnel over takes its old routing with it. */
		o = s.taboption('qwdtt', form.Flag, '_lanroute',
			_('Route LAN client traffic through this tunnel'),
			withDefault(_('on'), _('Adds a rule routing the LAN into this tunnel; narrow it on Network -> Routing.')));
		o.rmempty = false;
		o.depends('mode', 'rawtun');
		/* So that a table changed under Advanced Settings is carried into the
		   rule, which is otherwise left pointing at the old one. */
		o.forcewrite = true;

		/* Not a uci option of its own: the section it writes is what it reads
		   back. */
		o.cfgvalue = function(section_id) {
			return uci.get('network', section_id + '_rule') != null
				? this.enabled : this.disabled;
		};

		/* The rule steers traffic at a table whose only default route is the
		   one "Use default gateway" asks for. Without it the table holds
		   nothing the rule can use, and the LAN loses the internet instead of
		   gaining a tunnel - which looks like the tunnel failing rather than
		   like a box left unticked on another tab. */
		o.validate = function(section_id, value) {
			var gateway;

			if (value != this.enabled)
				return true;
			gateway = this.section.formvalue(section_id, 'defaultroute');
			if (gateway != null && gateway != '1')
				return _('This needs "Use default gateway" under Advanced Settings: without it the tunnel adds no default route for the rule to find, and the LAN would reach nothing.');
			return true;
		};

		o.write = function(section_id, value) {
			if (value != this.enabled)
				return dropSection(section_id + '_rule');

			addLanRule(section_id,
				this.section.formvalue(section_id, 'ip4table') ||
				tableOf(section_id) || freeTable());
		};

		o.remove = function(section_id) {
			dropSection(section_id + '_rule');
		};
	}
});
