/* ============================================================
   AgentForge Chat UI — SSE/Data Layer
   ============================================================ */

let state = {
  executionID: EXECUTION_ID || null,
  mode: INITIAL_MODE || 'view',
  currentState: null,
  templateID: null,
  templateName: null,
  currentMessageID: null,
  currentToolCalls: {},
  eventSource: null,
  reconnectAttempts: 0,
  reconnectTimer: null,
  startTime: null,
  timerInterval: null,
  streaming: false,
  stopped: false,
  restoring: false,
  // True after a continuation completes — suppresses restore card on re-render
  justContinued: false,
  sidebarExecs: [],
  renderedMessageIDs: {},
  streamedMessageIDs: {}
};

function connectSSE(executionID, skipReplay) {
  if (state.eventSource) {
    state.eventSource.close();
    state.eventSource = null;
  }
  state.reconnectAttempts = 0;
  _streamRawText = '';

  var url = '/api/executions/' + executionID + '/chat/stream' + (skipReplay ? '?skip_replay=1' : '');
  var es = new EventSource(url);
  state.eventSource = es;

  es.onopen = function() {
    state.reconnectAttempts = 0;
  };

  es.addEventListener('message_delta', function(e) {
    handleMessageDelta(JSON.parse(e.data));
  });

  es.addEventListener('message_start', function(e) {
    handleMessageStart(JSON.parse(e.data));
  });

  es.addEventListener('message_complete', function(e) {
    handleMessageComplete(JSON.parse(e.data));
  });

  es.addEventListener('step_complete', function(e) {
    handleStepComplete(JSON.parse(e.data));
  });

  es.addEventListener('tool_start', function(e) {
    handleToolStart(JSON.parse(e.data));
  });

  es.addEventListener('tool_delta', function(e) {
    handleToolDelta(JSON.parse(e.data));
  });

  es.addEventListener('tool_complete', function(e) {
    handleToolComplete(JSON.parse(e.data));
  });

  es.addEventListener('gate', function(e) {
    handleGate(JSON.parse(e.data));
  });

  es.addEventListener('gate_resolved', function(e) {
    handleGateResolved(JSON.parse(e.data));
  });

  es.addEventListener('state_change', function(e) {
    handleStateChange(JSON.parse(e.data));
  });

  es.addEventListener('execution_complete', function(e) {
    handleExecutionComplete(JSON.parse(e.data));
  });

  es.addEventListener('execution_error', function(e) {
    handleExecutionError(JSON.parse(e.data));
  });

  es.addEventListener('agent_warning', function(e) {
    handleAgentWarning(JSON.parse(e.data));
  });

  es.addEventListener('session_restoring', function(e) {
    handleSessionRestoring();
  });

  es.addEventListener('session_ready', function(e) {
    handleSessionReady();
  });

  es.addEventListener('restore_start', function(e) {
    handleRestoreStart();
  });

  es.addEventListener('restore_step', function(e) {
    handleRestoreStep(JSON.parse(e.data));
  });

  es.addEventListener('restore_complete', function(e) {
    handleRestoreComplete(JSON.parse(e.data));
  });

  es.addEventListener('restore_error', function(e) {
    handleRestoreError(JSON.parse(e.data));
  });

  es.addEventListener('conversation_updated', function() {
    // Skip reload if we're mid-response — content is already shown optimistically
    // and a full re-render would wipe the thinking block.
    if (state.awaitingResponse || state.streaming) return;
    // Server persisted the continuation — re-render the full conversation from DB
    // so the user's question and the new response are both visible.
    state.justContinued = true;
    loadChatHistory(state.executionID).then(function() {
      state.justContinued = false;
    });
  });

  es.onerror = function() {
    es.close();
    state.eventSource = null;
    scheduleReconnect(executionID);
  };
}

function scheduleReconnect(executionID) {
  if (state.reconnectTimer) {
    clearTimeout(state.reconnectTimer);
  }
  state.reconnectAttempts++;
  var delay = Math.min(1000 * Math.pow(2, state.reconnectAttempts - 1), 30000);
  state.reconnectTimer = setTimeout(function() {
    // In continue mode skip the event log replay — replaying accumulated events
    // (including old conversation_updated) mid-stream would wipe the current response.
    var skipReplay = state.mode === 'continue';
    connectSSE(executionID, skipReplay);
  }, delay);
}

function disconnectSSE() {
  if (state.eventSource) {
    state.eventSource.close();
    state.eventSource = null;
  }
  if (state.reconnectTimer) {
    clearTimeout(state.reconnectTimer);
    state.reconnectTimer = null;
  }
}

function handleMessageStart(data) {
  var msgID = data.payload ? data.payload.message_id : null;
  var role = data.payload ? data.payload.role : null;
  if (role === 'user') return;
  if (state.currentMessageID && msgID && state.currentMessageID === msgID) {
    return;
  }
  if (msgID && (state.renderedMessageIDs[msgID] || state.streamedMessageIDs[msgID])) {
    state.currentMessageID = msgID;
    return;
  }
  // Finalize or discard the current streaming bubble before starting a new message
  _finalizeStreamingBubble();
  if (state.currentMessageID) {
    state.streamedMessageIDs[state.currentMessageID] = true;
  }
  _streamRawText = '';
  state.currentMessageID = msgID;
  state.streaming = true;
  // Bubble created lazily in handleMessageDelta when first text arrives
}

function _finalizeStreamingBubble() {
  if (_mdRenderTimer) {
    clearTimeout(_mdRenderTimer);
    _mdRenderTimer = null;
  }
  var block = document.getElementById('thinking-block');
  if (!block) return;
  block.id = '';

  var text = _streamRawText;
  if (!text.trim()) {
    if (state.awaitingResponse) {
      // A response is still coming — keep the placeholder visible, just restore its ID
      block.id = 'thinking-block';
      return;
    }
    var row = block.parentNode;
    if (row) row.remove();
    return;
  }

  // Finalize body text
  var tbody = block.querySelector('.thinking-body');
  if (tbody) tbody.textContent = text;

  // Update header: blip → done dot, label → "Thought for Xs", chevron → ▸
  var hdr = block.querySelector('.thinking-header');
  if (hdr) {
    var blip = hdr.querySelector('.thinking-blip');
    if (blip) blip.className = 'thinking-done-icon';
    var lbl = hdr.querySelector('.thinking-label');
    if (lbl) {
      var secs = _thinkingStartTime ? ((Date.now() - _thinkingStartTime) / 1000).toFixed(1) : '';
      lbl.textContent = secs ? 'Thought for ' + secs + 's' : 'Thought';
    }
    var chev = hdr.querySelector('.thinking-chevron');
    if (chev) chev.textContent = '▸';
    if (tbody) tbody.classList.add('thinking-collapsed');
  }
  block.classList.add('thinking-done');
  state.awaitingResponse = false;
  _thinkingStartTime = 0;

  // Append the rendered answer bubble to the same row
  var row = block.parentNode;
  var bubble = document.createElement('div');
  bubble.className = 'message-bubble assistant';
  bubble.innerHTML = renderMarkdown(text);
  row.appendChild(bubble);

  if (!row.querySelector('.artifact-chip')) {
    attachArtifactChips(row, text, true);
  }
}

var _mdRenderTimer = null;
var _streamRawText = '';
var _thinkingStartTime = 0;
var _canvasArtifact = null;
function _showConnecting(text) {
  var container = document.getElementById('message-container');
  if (!container) return;
  var hasReal = container.querySelector('.message-row, .tool-badge, .approval-card, .agent-welcome, .thinking-block');
  if (hasReal) return;
  var existing = container.querySelector('.chat-connecting');
  if (existing) { existing.querySelector('.chat-connecting-text').textContent = text || 'Connecting…'; return; }
  var row = document.createElement('div');
  row.className = 'chat-connecting';
  var blip = document.createElement('span');
  blip.className = 'thinking-blip';
  row.appendChild(blip);
  var lbl = document.createElement('span');
  lbl.className = 'chat-connecting-text';
  lbl.textContent = text || 'Connecting…';
  row.appendChild(lbl);
  container.appendChild(row);
}

function _removeConnecting() {
  var el = document.querySelector('.chat-connecting');
  if (el) el.remove();
}

function _showThinkingPlaceholder() {
  if (document.getElementById('thinking-block')) return;
  if (!_thinkingStartTime) _thinkingStartTime = Date.now(); // preserve timing across re-renders
  state.awaitingResponse = true;
  var container = document.getElementById('message-container');
  var row = document.createElement('div');
  row.className = 'message-row assistant';

  var block = document.createElement('div');
  block.className = 'thinking-block';
  block.id = 'thinking-block';

  var hdr = document.createElement('div');
  hdr.className = 'thinking-header';

  var blip = document.createElement('span');
  blip.className = 'thinking-blip';
  hdr.appendChild(blip);

  var lbl = document.createElement('span');
  lbl.className = 'thinking-label';
  lbl.textContent = 'Thinking…';
  hdr.appendChild(lbl);

  var chev = document.createElement('span');
  chev.className = 'thinking-chevron';
  chev.textContent = '▾';
  hdr.appendChild(chev);

  hdr.addEventListener('click', function() {
    var tbody = block.querySelector('.thinking-body');
    if (!tbody) return;
    var nowCollapsed = tbody.classList.toggle('thinking-collapsed');
    chev.textContent = nowCollapsed ? '▸' : '▾';
  });

  block.appendChild(hdr);

  var tbody = document.createElement('div');
  tbody.className = 'thinking-body thinking-collapsed';
  block.appendChild(tbody);

  row.appendChild(block);
  container.appendChild(row);
  scrollToBottom();
}

function handleMessageDelta(data) {
  if (!data.payload) return;
  dismissAgentWelcome();
  if (state.currentMessageID &&
      (state.renderedMessageIDs[state.currentMessageID] ||
       state.streamedMessageIDs[state.currentMessageID])) {
    return;
  }
  var content = data.payload.content || '';
  if (!content) return;
  _streamRawText += content;

  _showThinkingPlaceholder();

  if (!_mdRenderTimer) {
    _mdRenderTimer = setTimeout(function() {
      _mdRenderTimer = null;
      var block = document.getElementById('thinking-block');
      if (block) {
        var tbody = block.querySelector('.thinking-body');
        if (tbody) tbody.textContent = _streamRawText;
      }
    }, 100);
  }
  scrollToBottom();
}

function handleStepComplete(data) {
  _finalizeStreamingBubble();
  _streamRawText = '';
  if (state.currentMessageID) {
    state.streamedMessageIDs[state.currentMessageID] = true;
  }
  state.currentMessageID = null;
  scrollToBottom();
}

function handleMessageComplete(data) {
  handleStepComplete(data);
  state.streaming = false;
}

function toolIconClass(toolName) {
  var name = (toolName || '').toLowerCase();
  if (name.indexOf('grep') !== -1 || name.indexOf('search') !== -1 || name.indexOf('ripgrep') !== -1) return 'icon-grep';
  if (name.indexOf('read') !== -1 || name.indexOf('cat') !== -1 || name.indexOf('view') !== -1) return 'icon-read';
  if (name.indexOf('bash') !== -1 || name.indexOf('sh') !== -1 || name.indexOf('shell') !== -1 || name.indexOf('terminal') !== -1) return 'icon-bash';
  if (name.indexOf('write') !== -1 || name.indexOf('edit') !== -1 || name.indexOf('create') !== -1) return 'icon-write';
  if (name.indexOf('glob') !== -1 || name.indexOf('ls') !== -1 || name.indexOf('list') !== -1) return 'icon-glob';
  if (name.indexOf('mcp') !== -1 || name.indexOf('plugin') !== -1 || name.indexOf('connect') !== -1) return 'icon-mcp';
  if (name.indexOf('web') !== -1 || name.indexOf('fetch') !== -1 || name.indexOf('http') !== -1 || name.indexOf('url') !== -1) return 'icon-web';
  return 'icon-bash';
}

function handleToolStart(data) {
  if (!data.payload) return;
  var tc = data.payload;
  var toolID = tc.call_id || 'tool-' + Date.now();
  var container = document.getElementById('message-container');
  var badge = document.createElement('div');
  badge.className = 'tool-badge running';
  badge.id = 'tool-' + toolID;
  badge.title = 'Click to expand';

  var toolName = tc.tool_name || 'tool';
  var args = tc.tool_args || '';
  var argsSummary = args;
  if (argsSummary.length > 60) argsSummary = argsSummary.substring(0, 60) + '...';

  var icon = document.createElement('span');
  icon.className = 'tool-icon ' + toolIconClass(toolName);
  badge.appendChild(icon);

  var nameSpan = document.createElement('span');
  nameSpan.className = 'tool-name';
  nameSpan.textContent = escapeHtml(toolName);
  badge.appendChild(nameSpan);

  if (argsSummary) {
    var argsSpan = document.createElement('span');
    argsSpan.className = 'tool-args-summary';
    argsSpan.textContent = escapeHtml(argsSummary);
    badge.appendChild(argsSpan);
  }

  var spinner = document.createElement('span');
  spinner.className = 'tool-spinner';
  badge.appendChild(spinner);

  badge.addEventListener('click', function() {
    expandToolCall(toolID);
  });

  container.appendChild(badge);
  state.currentToolCalls[toolID] = { badge: badge, name: toolName, args: args, output: '', expanded: false };
  scrollToBottom();
}

function handleToolDelta(data) {
  if (!data.payload) return;
  var toolID = data.payload.call_id;
  if (!toolID) return;
  var badge = document.getElementById('tool-' + toolID);
  if (!badge) return;
  var output = data.payload.output || '';
  var tc = state.currentToolCalls[toolID];
  if (tc) tc.output += output;

  if (badge.classList.contains('expanded')) {
    var code = badge.querySelector('.tool-detail pre code');
    if (code) {
      code.textContent += output;
      scrollToBottom();
    }
  }
}

function handleToolComplete(data) {
  if (!data.payload) return;
  var toolID = data.payload.call_id;
  if (!toolID) return;
  var badge = document.getElementById('tool-' + toolID);
  if (!badge) return;

  var result = data.payload.result || '';
  var dur = data.payload.duration_ms;
  var success = data.payload.success !== false;
  var completedArgs = data.payload.tool_args || '';
  var tc = state.currentToolCalls[toolID];
  if (tc) {
    tc.result = result;
    tc.duration = dur;
    tc.success = success;
    if (completedArgs && completedArgs !== '{}' && completedArgs !== 'null' && !tc.args) {
      tc.args = completedArgs;
      var existingArgsSpan = badge.querySelector('.tool-args-summary');
      var summary = completedArgs.length > 60 ? completedArgs.substring(0, 60) + '...' : completedArgs;
      if (existingArgsSpan) {
        existingArgsSpan.textContent = escapeHtml(summary);
      } else {
        var argsSpan = document.createElement('span');
        argsSpan.className = 'tool-args-summary';
        argsSpan.textContent = escapeHtml(summary);
        var nameSpan = badge.querySelector('.tool-name');
        if (nameSpan) nameSpan.after(argsSpan);
        else badge.appendChild(argsSpan);
      }
    }
  }

  badge.classList.remove('running');
  badge.classList.add('done');
  badge.title = 'Click to expand';

  var spinner = badge.querySelector('.tool-spinner');
  if (spinner) spinner.remove();

  var statusIndicator = document.createElement('span');
  statusIndicator.className = 'tool-status ' + (success ? 'success' : 'error');
  badge.appendChild(statusIndicator);

  if (dur) {
    var durSpan = document.createElement('span');
    durSpan.className = 'tool-duration';
    durSpan.textContent = formatDuration(dur);
    badge.appendChild(durSpan);
  }

  scrollToBottom();
}

function expandToolCall(toolID) {
  var badge = document.getElementById('tool-' + toolID);
  if (!badge) return;
  var tc = state.currentToolCalls[toolID];
  if (!tc) return;

  if (badge.classList.contains('expanded')) {
    badge.classList.remove('expanded');
    badge.title = 'Click to expand';
    tc.expanded = false;
    var detail = badge.querySelector('.tool-detail-container');
    if (detail) detail.remove();
    return;
  }

  badge.classList.add('expanded');
  badge.title = 'Click to collapse';
  tc.expanded = true;

  var existing = badge.querySelector('.tool-detail-container');
  if (existing) existing.remove();

  var detailContainer = document.createElement('div');
  detailContainer.className = 'tool-detail-container';

  if (tc.args) {
    var argsDiv = document.createElement('div');
    argsDiv.className = 'tool-detail';
    var label = document.createElement('div');
    label.className = 'detail-label';
    label.textContent = 'Args';
    argsDiv.appendChild(label);
    var pre = document.createElement('pre');
    var code = document.createElement('code');
    code.textContent = tc.args;
    pre.appendChild(code);
    argsDiv.appendChild(pre);
    detailContainer.appendChild(argsDiv);
  }

  var output = tc.output || tc.result || '';
  if (output) {
    var outDiv = document.createElement('div');
    outDiv.className = 'tool-detail';
    var label = document.createElement('div');
    label.className = 'detail-label';
    label.textContent = 'Output';
    outDiv.appendChild(label);
    var pre = document.createElement('pre');
    var code = document.createElement('code');
    code.textContent = output;
    pre.appendChild(code);
    outDiv.appendChild(pre);
    detailContainer.appendChild(outDiv);
  }

  if (tc.duration) {
    var durDiv = document.createElement('div');
    durDiv.className = 'tool-detail';
    var label = document.createElement('div');
    label.className = 'detail-label';
    label.textContent = 'Duration';
    durDiv.appendChild(label);
    var durSpan = document.createElement('span');
    durSpan.className = 'tool-detail-duration';
    durSpan.textContent = formatDuration(tc.duration);
    durDiv.appendChild(durSpan);
    detailContainer.appendChild(durDiv);
  }

  badge.appendChild(detailContainer);
  scrollToBottom();
}

function collapseAllToolCalls() {
  var badges = document.querySelectorAll('.tool-badge.expanded');
  for (var i = 0; i < badges.length; i++) {
    var badge = badges[i];
    var id = badge.id;
    if (id && id.indexOf('tool-') === 0) {
      expandToolCall(id.substring(5));
    }
  }
}

function handleGate(data) {
  if (!data.payload) return;
  var p = data.payload;
  var permID = p.permission_id || 'unknown';
  var title = p.title || 'Action requires approval';
  var body = p.agent_draft || '';
  var toolType = p.tool_type || '';
  var confidence = p.confidence;
  var args = p.args || {};

  var container = document.getElementById('message-container');
  var card = document.createElement('div');
  card.className = 'approval-card';
  card.id = 'gate-' + permID;

  var header = document.createElement('div');
  header.className = 'ac-header';
  var icon = document.createElement('span');
  icon.className = 'ac-icon';
  icon.textContent = '\u26A0';
  header.appendChild(icon);
  var titleSpan = document.createElement('span');
  titleSpan.className = 'ac-title';
  titleSpan.textContent = 'Agent wants to: ' + title;
  header.appendChild(titleSpan);
  card.appendChild(header);

  if (toolType) {
    var bodyDiv = document.createElement('div');
    bodyDiv.className = 'ac-body';
    var toolBadge = document.createElement('span');
    toolBadge.className = 'tool-icon-badge';
    var toolIcon = document.createElement('span');
    toolIcon.className = 'tool-icon ' + toolIconClass(toolType);
    toolBadge.appendChild(toolIcon);
    var toolName = document.createElement('span');
    toolName.textContent = toolType;
    toolBadge.appendChild(toolName);
    bodyDiv.appendChild(toolBadge);
    if (Object.keys(args).length > 0) {
      var argsPre = document.createElement('pre');
      argsPre.className = 'ac-args';
      argsPre.textContent = JSON.stringify(args, null, 2);
      bodyDiv.appendChild(argsPre);
    }
    card.appendChild(bodyDiv);
  }

  if (confidence != null) {
    var confBadge = document.createElement('span');
    confBadge.className = 'confidence-badge ' + confidenceLevel(confidence);
    confBadge.textContent = 'Confidence: ' + (confidence * 100).toFixed(0) + '%';
    card.appendChild(confBadge);
  }

  var textarea = document.createElement('textarea');
  textarea.className = 'ac-draft';
  textarea.readOnly = true;
  textarea.value = body;
  card.appendChild(textarea);

  var countdown = document.createElement('div');
  countdown.className = 'ac-countdown';
  countdown.innerHTML = 'Auto-approves in: <span class="countdown-timer">--</span>';
  card.appendChild(countdown);

  var actions = document.createElement('div');
  actions.className = 'ac-actions';

  var btnApprove = document.createElement('button');
  btnApprove.className = 'btn-approve';
  btnApprove.textContent = 'Approve';
  btnApprove.addEventListener('click', function() {
    approveGate(permID);
  });
  actions.appendChild(btnApprove);

  var btnEdit = document.createElement('button');
  btnEdit.className = 'btn-edit';
  btnEdit.textContent = 'Edit & Approve';
  var editClickHandler = function() {
    textarea.readOnly = false;
    textarea.focus();
    btnEdit.textContent = 'Submit Edit';
    btnEdit.className = 'btn-approve';
    btnEdit.removeEventListener('click', editClickHandler);
    btnEdit.addEventListener('click', function() {
      approveWithEdit(permID, textarea.value);
    });
  };
  btnEdit.addEventListener('click', editClickHandler);
  actions.appendChild(btnEdit);

  var btnReject = document.createElement('button');
  btnReject.className = 'btn-reject';
  btnReject.textContent = 'Reject';
  btnReject.addEventListener('click', function() {
    rejectGate(permID);
  });
  actions.appendChild(btnReject);

  var btnReinvestigate = document.createElement('button');
  btnReinvestigate.className = 'btn-reinvestigate';
  btnReinvestigate.textContent = 'Re-investigate';
  btnReinvestigate.addEventListener('click', function() {
    reinvestigateGate(permID);
  });
  actions.appendChild(btnReinvestigate);

  card.appendChild(actions);
  container.appendChild(card);

  state.mode = 'gate';

  var gateTime = p.timestamp ? new Date(p.timestamp).getTime() : Date.now();
  var expiry = gateTime + 86400000;
  updateCountdown(card, expiry);
  card._countdownInterval = setInterval(function() {
    updateCountdown(card, expiry);
  }, 1000);

  scrollToBottom();
}

function updateCountdown(card, expiry) {
  var timer = card.querySelector('.countdown-timer');
  if (!timer) return;
  var now = Date.now();
  var remaining = expiry - now;
  if (remaining <= 0) {
    timer.textContent = 'Expired';
    return;
  }
  var h = Math.floor(remaining / 3600000);
  var m = Math.floor((remaining % 3600000) / 60000);
  var s = Math.floor((remaining % 60000) / 1000);
  timer.textContent = h + 'h ' + m + 'm ' + s + 's';
}

function confidenceLevel(val) {
  if (val >= 0.7) return 'high';
  if (val >= 0.4) return 'medium';
  return 'low';
}

function approveGate(permissionID) {
  if (!state.executionID) return;
  fetch('/api/executions/' + state.executionID + '/approve', { method: 'POST' })
    .then(function() {});
}

function approveWithEdit(permissionID, editedDraft) {
  if (!state.executionID) return;
  var output;
  try {
    output = JSON.parse(editedDraft);
  } catch (e) {
    output = { text: editedDraft };
  }
  fetch('/api/executions/' + state.executionID + '/approve-with-edit', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ output: output })
  }).then(function() {});
}

function rejectGate(permissionID) {
  if (!state.executionID) return;
  fetch('/api/executions/' + state.executionID + '/reject', { method: 'POST' })
    .then(function() {});
}

function reinvestigateGate(permissionID) {
  if (!state.executionID) return;
  fetch('/api/executions/' + state.executionID + '/re-investigate', { method: 'POST' })
    .then(function() {});
}

function handleGateResolved(data) {
  if (!data.payload) return;
  var permID = data.payload.permission_id;
  var decision = data.payload.decision || 'resolved';
  var cards = document.querySelectorAll('.approval-card');
  for (var i = 0; i < cards.length; i++) {
    var card = cards[i];
    if (!permID || card.id === 'gate-' + permID) {
      if (card._countdownInterval) {
        clearInterval(card._countdownInterval);
      }
      card.innerHTML = '';
      var resolved = document.createElement('div');
      resolved.className = 'ac-resolved';
      var statusSpan = document.createElement('span');
      var decisionText = '';
      var isApproved = (decision === 'approved' || decision === 'edited');
      if (isApproved) {
        statusSpan.className = 'approved';
        decisionText = '\u2713 Approved' + (decision === 'edited' ? ' (edited)' : '');
      } else {
        statusSpan.className = 'rejected';
        decisionText = '\u2717 Rejected';
      }
      statusSpan.textContent = decisionText;
      resolved.appendChild(statusSpan);
      var ts = data.payload.timestamp || '';
      if (ts) {
        var timeSpan = document.createElement('span');
        timeSpan.className = 'ac-resolved-time';
        timeSpan.textContent = new Date(ts).toLocaleTimeString();
        resolved.appendChild(timeSpan);
      }
      card.appendChild(resolved);
    }
  }
}

function handleStateChange(data) {
  if (!data.payload) return;
  var newState = data.payload.state;
  var reason = data.payload.reason || '';
  state.currentState = newState;
  renderStatusBar(data);
  var input = document.getElementById('chat-input');
  var sendBtn = document.getElementById('send-btn');
  var stopBtn = document.getElementById('stop-btn');
  var modeEl = document.getElementById('input-mode');
  if (newState === 'queued' || newState === 'received' || newState === 'provisioning') {
    _showConnecting('Starting up…');
  } else if (newState === 'executing' || newState === 'steer') {
    _removeConnecting();
    input.disabled = true;
    sendBtn.disabled = true;
    stopBtn.style.display = 'flex';
    if (modeEl) modeEl.textContent = 'Agent is thinking...';
    state.stopped = false;
    if (!state.startTime) {
      state.startTime = Date.now();
      startTimer();
    }
    _showThinkingPlaceholder();
  } else if (newState === 'idle' || newState === 'completed') {
    _removeConnecting();
    if (!state.stopped) {
      input.disabled = false;
      sendBtn.disabled = false;
    }
    stopBtn.style.display = 'none';
    if (modeEl) modeEl.textContent = '';
    if (newState === 'completed' || newState === 'idle') {
      _finalizeStreamingBubble();
      _streamRawText = '';
      state.streaming = false;
      state.currentMessageID = null;
      stopTimer();
    }
    // Show welcome screen if the chat just became ready with no messages yet
    if (newState === 'idle') {
      var container = document.getElementById('message-container');
      var hasContent = container.querySelector('.message-row, .tool-badge, .approval-card');
      if (!hasContent && state.templateID && !container.querySelector('.agent-welcome')) {
        var tmpl = findTemplateByID(state.templateID);
        if (tmpl) showAgentWelcome(tmpl);
      }
    }
  } else if (newState === 'error' || newState === 'failed') {
    input.disabled = false;
    sendBtn.disabled = true;
    stopBtn.style.display = 'none';
    if (modeEl) modeEl.textContent = '';
    stopTimer();
  }
  updateSidebarState();
}

function handleExecutionComplete(data) {
  // Don't let replayed execution_complete destroy the restore card that's in progress.
  if (state.restoring) return;

  var terminalState = (data.payload && data.payload.state) ? data.payload.state : 'completed';
  var failed = terminalState === 'failed' || terminalState === 'dead_letter';
  var hasSession = !failed && data.payload && data.payload.has_session;
  state.currentState = terminalState;
  _finalizeStreamingBubble();
  _streamRawText = '';
  state.streaming = false;
  state.currentMessageID = null;
  var container = document.getElementById('message-container');
  var existing = container.querySelectorAll('.status-indicator.complete, .status-indicator.error, .divider.continue, .restore-card');
  for (var i = 0; i < existing.length; i++) { existing[i].remove(); }
  var div = document.createElement('div');
  div.className = failed ? 'status-indicator error' : 'status-indicator complete';
  var dur = (data.payload && data.payload.duration_ms) ? data.payload.duration_ms : 0;
  if (!dur && state.startTime) {
    dur = Date.now() - state.startTime;
  }
  var failErr = failed && data.payload && data.payload.error ? data.payload.error : '';
  div.textContent = failed
    ? 'Execution failed' + (failErr ? ': ' + failErr : '')
    : 'Execution complete' + (dur ? ' (' + formatDuration(dur) + ')' : '');
  container.appendChild(div);
  document.getElementById('stop-btn').style.display = 'none';
  document.getElementById('input-mode').textContent = '';
  stopTimer();

  // After a live execution, always enable input immediately — restoration
  // happens transparently when the user sends their first follow-up.
  // The restore card only appears on cold page-load of a completed session.
  if (!failed) {
    var input = document.getElementById('chat-input');
    var sendBtn = document.getElementById('send-btn');
    input.disabled = false;
    input.placeholder = 'Type a message…';
    sendBtn.disabled = false;
    if (state.mode === 'continue' || hasSession) {
      showContinueDivider();
    }
  }
  scrollToBottom();
}

// showStoredFailure renders a failed run's recorded error (page load).
function showStoredFailure(errText) {
  var container = document.getElementById('message-container');
  var old = container.querySelectorAll('.status-indicator.error');
  for (var i = 0; i < old.length; i++) { old[i].remove(); }
  var div = document.createElement('div');
  div.className = 'status-indicator error';
  div.innerHTML = '<span>' + escapeHtml('Execution failed' + (errText ? ': ' + errText : '')) + '</span>';
  container.appendChild(div);
  scrollToBottom();
}

function handleExecutionError(data) {
  var container = document.getElementById('message-container');
  var div = document.createElement('div');
  div.className = 'status-indicator error';
  var errMsg = data.payload ? data.payload.error || 'Execution failed' : 'Execution failed';
  div.innerHTML = '<span>' + escapeHtml(errMsg) + '</span>';
  container.appendChild(div);
  document.getElementById('stop-btn').style.display = 'none';
  document.getElementById('input-mode').textContent = '';
  stopTimer();
  scrollToBottom();
}

function handleAgentWarning(data) {
  var container = document.getElementById('message-container');
  var div = document.createElement('div');
  div.className = 'status-indicator warning';
  var msg = data.payload ? data.payload.message || 'Agent encountered an issue, retrying...' : 'Agent encountered an issue, retrying...';
  div.innerHTML = '<span>' + escapeHtml(msg || 'Agent encountered an issue, retrying...') + '</span>';
  container.appendChild(div);
  scrollToBottom();
}

function handleSessionRestoring() {
  document.getElementById('session-restoring').classList.add('active');
  var input = document.getElementById('chat-input');
  input.disabled = true;
  document.getElementById('send-btn').disabled = true;
}

function handleSessionReady() {
  document.getElementById('session-restoring').classList.remove('active');
  var input = document.getElementById('chat-input');
  input.disabled = false;
  document.getElementById('send-btn').disabled = false;
}

function sendMessage(text) {
  if (!state.executionID || !text.trim()) return;
  dismissAgentWelcome();
  var input = document.getElementById('chat-input');
  var sendBtn = document.getElementById('send-btn');
  input.disabled = true;
  sendBtn.disabled = true;

  appendUserMessage(text);
  _showThinkingPlaceholder();

  if (state.mode === 'continue') {
    // Connect with skip_replay=1 — the conversation is already rendered from
    // history; replaying the accumulated event log would ghost-duplicate all
    // previous responses once per new message sent.
    connectSSE(state.executionID, true);
  }

  var url = '/api/executions/' + state.executionID + '/continue';
  fetch(url, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ message: text })
  })
  .then(function(res) { return res.json(); })
  .then(function(data) {
    if (!data.ok) {
      appendErrorMessage(data.error || 'Failed to send message');
      state.awaitingResponse = false;
      _thinkingStartTime = 0;
      var ph = document.getElementById('thinking-block');
      if (ph && ph.parentNode) ph.parentNode.remove();
      input.disabled = false;
      sendBtn.disabled = false;
      if (state.eventSource) {
        state.eventSource.close();
        state.eventSource = null;
      }
      return;
    }
    state.startTime = Date.now();
    startTimer();
  })
  .catch(function(err) {
    appendErrorMessage('Network error: ' + err.message);
    state.awaitingResponse = false;
    _thinkingStartTime = 0;
    var ph = document.getElementById('thinking-block');
    if (ph && ph.parentNode) ph.parentNode.remove();
    input.disabled = false;
    sendBtn.disabled = false;
    if (state.eventSource) {
      state.eventSource.close();
      state.eventSource = null;
    }
  });

  input.value = '';
  input.style.height = 'auto';
}

function stopGeneration() {
  if (!state.executionID) return;
  state.stopped = true;
  document.getElementById('stop-btn').style.display = 'none';
  var input = document.getElementById('chat-input');
  input.disabled = false;
  document.getElementById('send-btn').disabled = false;
  document.getElementById('input-mode').textContent = 'Stopped';

  _finalizeStreamingBubble();
  _streamRawText = '';
  state.streaming = false;

  fetch('/api/executions/' + state.executionID + '/stop', { method: 'POST' })
    .catch(function() {});
}

function appendUserMessage(text) {
  var container = document.getElementById('message-container');
  var row = document.createElement('div');
  row.className = 'message-row user';
  var roleLabel = document.createElement('div');
  roleLabel.className = 'message-role-label';
  roleLabel.textContent = 'You';
  row.appendChild(roleLabel);
  var bubble = document.createElement('div');
  bubble.className = 'message-bubble user';
  bubble.textContent = text;
  row.appendChild(bubble);
  container.appendChild(row);
  scrollToBottom();
}

function appendErrorMessage(msg) {
  var container = document.getElementById('message-container');
  var div = document.createElement('div');
  div.className = 'status-indicator error';
  div.textContent = msg;
  container.appendChild(div);
  scrollToBottom();
}

function showContinueDivider() {
  var container = document.getElementById('message-container');
  var div = document.createElement('div');
  div.className = 'divider continue';
  div.textContent = 'Execution completed — you can continue the conversation';
  container.appendChild(div);
  scrollToBottom();
}

/* ============================================================
   Session Restore UX
   ============================================================ */

var _restoreCard = null;
var _restoreSteps = { provisioning: null, restoring: null, starting: null };
var _restoreProgress = null;
var _stepOrder = ['provisioning', 'restoring', 'starting'];
var _stepLabels = { provisioning: 'Provisioning sandbox', restoring: 'Restoring session', starting: 'Starting AI runtime' };

function showRestoreCard(msgCount) {
  var container = document.getElementById('message-container');
  var existing = container.querySelector('.restore-card');
  if (existing) existing.remove();

  var card = document.createElement('div');
  card.className = 'restore-card';
  card.id = 'restore-card';

  var metaText = msgCount != null ? msgCount + ' messages · ' : '';

  card.innerHTML =
    '<div class="restore-card-header">' +
      '<div class="restore-card-icon">↺</div>' +
      '<div>' +
        '<div class="restore-card-title">Session Preserved</div>' +
        '<div class="restore-card-meta">' + metaText + 'Restore context to continue</div>' +
      '</div>' +
    '</div>' +
    '<div class="restore-card-body">' +
      '<div class="restore-card-desc">Your AI session was saved. Restore it to continue with full context — the agent will remember everything it did.</div>' +
      '<button class="restore-btn" id="restore-trigger-btn"><span class="btn-icon">↺</span> Restore Context</button>' +
    '</div>';

  container.appendChild(card);
  _restoreCard = card;

  document.getElementById('restore-trigger-btn').addEventListener('click', triggerRestore);

  var input = document.getElementById('chat-input');
  input.disabled = true;
  input.placeholder = 'Restore context to continue…';
  document.getElementById('send-btn').disabled = true;
  document.getElementById('input-mode').textContent = '';

  scrollToBottom();
}

function triggerRestore() {
  if (!state.executionID) return;
  var btn = document.getElementById('restore-trigger-btn');
  if (btn) { btn.disabled = true; btn.innerHTML = '<span class="btn-icon">↺</span> Restoring…'; }

  // Set restoring flag BEFORE connecting SSE so that the execution_complete replay
  // from the event log does not destroy the restore card UI.
  // Connect with skip_replay=1 so the old event log isn't replayed to the browser —
  // those events would ghost-render the original conversation again.
  state.restoring = true;
  if (!state.eventSource) {
    connectSSE(state.executionID, true);
  }

  fetch('/api/executions/' + state.executionID + '/restore', { method: 'POST' })
    .then(function(res) { return res.json(); })
    .then(function(data) {
      if (!data.ok) {
        state.restoring = false;
        handleRestoreError({ payload: { error: data.error || 'Restore failed' } });
      }
    })
    .catch(function(err) {
      state.restoring = false;
      handleRestoreError({ payload: { error: 'Network error: ' + err.message } });
    });
}

function handleRestoreStart() {
  var card = document.getElementById('restore-card');
  if (!card) return;

  var body = card.querySelector('.restore-card-body');
  body.innerHTML =
    '<div class="restore-progress"><div class="restore-progress-fill" id="restore-progress-fill"></div></div>' +
    '<div class="restore-steps" id="restore-steps-list"></div>';

  _restoreProgress = document.getElementById('restore-progress-fill');
  var stepsList = document.getElementById('restore-steps-list');
  _restoreSteps = {};

  for (var i = 0; i < _stepOrder.length; i++) {
    var key = _stepOrder[i];
    var row = document.createElement('div');
    row.className = 'restore-step';
    row.id = 'restore-step-' + key;
    row.innerHTML =
      '<div class="restore-step-icon"><div class="step-spinner" style="display:none"></div><div class="step-check" style="display:none">✓</div></div>' +
      '<div class="restore-step-label">' + _stepLabels[key] + '</div>' +
      '<div class="restore-step-detail" id="restore-step-detail-' + key + '"></div>';
    stepsList.appendChild(row);
    _restoreSteps[key] = row;
  }

  scrollToBottom();
}

function handleRestoreStep(data) {
  var payload = data.payload || data;
  var step = payload.step;
  var done = payload.done;
  var detail = payload.count != null ? payload.count + ' msgs' : '';

  var row = document.getElementById('restore-step-' + step);
  if (!row) return;

  var spinner = row.querySelector('.step-spinner');
  var check = row.querySelector('.step-check');
  var detailEl = document.getElementById('restore-step-detail-' + step);

  if (done) {
    row.className = 'restore-step done';
    if (spinner) spinner.style.display = 'none';
    if (check) check.style.display = 'block';
    if (detailEl && detail) detailEl.textContent = detail;
    // Advance progress bar
    var doneCount = 0;
    for (var i = 0; i < _stepOrder.length; i++) {
      var r = document.getElementById('restore-step-' + _stepOrder[i]);
      if (r && r.classList.contains('done')) doneCount++;
    }
    if (_restoreProgress) _restoreProgress.style.width = Math.round((doneCount / _stepOrder.length) * 100) + '%';
    // Activate next step
    var idx = _stepOrder.indexOf(step);
    if (idx >= 0 && idx + 1 < _stepOrder.length) {
      var nextRow = document.getElementById('restore-step-' + _stepOrder[idx + 1]);
      if (nextRow) {
        nextRow.className = 'restore-step active';
        var ns = nextRow.querySelector('.step-spinner');
        if (ns) ns.style.display = 'block';
      }
    }
  } else {
    row.className = 'restore-step active';
    if (spinner) spinner.style.display = 'block';
    if (check) check.style.display = 'none';
  }
  scrollToBottom();
}

function handleRestoreComplete(data) {
  var payload = data.payload || data;
  var msgCount = payload.message_count || 0;
  var card = document.getElementById('restore-card');
  if (card) {
    card.className = 'restore-card complete';
    var body = card.querySelector('.restore-card-body');
    if (body) {
      body.innerHTML =
        '<div class="restore-complete-msg">' +
          '<span class="complete-icon">✓</span>' +
          '<span>Context restored' + (msgCount ? ' · ' + msgCount + ' messages loaded' : '') + ' — ready to continue</span>' +
        '</div>';
    }
    // Fade out the card after a brief moment
    setTimeout(function() {
      card.style.transition = 'opacity 0.4s, transform 0.4s';
      card.style.opacity = '0';
      card.style.transform = 'translateY(-4px)';
      setTimeout(function() { if (card.parentNode) card.parentNode.removeChild(card); }, 400);
    }, 1200);
  }

  state.restoring = false;
  // Enable input with glow animation
  setTimeout(function() {
    var input = document.getElementById('chat-input');
    var sendBtn = document.getElementById('send-btn');
    var inputArea = document.querySelector('.input-area');
    input.disabled = false;
    input.placeholder = 'Continue the conversation…';
    sendBtn.disabled = false;
    if (inputArea) {
      inputArea.classList.add('context-ready');
      setTimeout(function() { inputArea.classList.remove('context-ready'); }, 800);
    }
    input.focus();
    document.getElementById('input-mode').textContent = '';
  }, 800);
}

function handleRestoreError(data) {
  state.restoring = false;
  var payload = data.payload || data;
  var errMsg = payload.error || 'Restore failed';
  var card = document.getElementById('restore-card');
  if (card) {
    card.className = 'restore-card error';
    var body = card.querySelector('.restore-card-body');
    if (body) {
      body.innerHTML =
        '<div class="restore-error-msg">⚠ ' + escapeHtml(errMsg) + '</div>' +
        '<button class="restore-btn" id="restore-trigger-btn" style="margin-top:10px;background:var(--error)"><span class="btn-icon">↺</span> Retry</button>';
      var retryBtn = document.getElementById('restore-trigger-btn');
      if (retryBtn) retryBtn.addEventListener('click', triggerRestore);
    }
  }
}

/* ============================================================
   AgentForge Chat UI — Rendering Layer
   ============================================================ */

function renderMarkdown(text) {
  if (!text) return '';
  try {
    var html = marked.parse(text);
    html = DOMPurify.sanitize(html);
    var temp = document.createElement('div');
    temp.innerHTML = html;
    var codes = temp.querySelectorAll('pre code');
    for (var i = 0; i < codes.length; i++) {
      var code = codes[i];
      var lang = '';
      if (code.className) {
        var m = code.className.match(/language-(\w+)/);
        if (m) lang = m[1];
      }
      try {
        var highlighted = lang
          ? hljs.highlight(code.textContent, { language: lang }).value
          : hljs.highlightAuto(code.textContent).value;
        code.innerHTML = highlighted;
        code.classList.add('hljs');
      } catch (e) {}
    }
    return temp.innerHTML;
  } catch (e) {
    return escapeHtml(text);
  }
}

function syntaxHighlight(code, lang) {
  try {
    if (lang) {
      return hljs.highlight(code, { language: lang }).value;
    }
    return hljs.highlightAuto(code).value;
  } catch (e) {
    return escapeHtml(code);
  }
}

function escapeHtml(str) {
  var div = document.createElement('div');
  div.textContent = str;
  return div.innerHTML;
}

function formatDuration(ms) {
  if (!ms) return '';
  if (ms < 1000) return ms + 'ms';
  if (ms < 60000) return (ms / 1000).toFixed(1) + 's';
  var m = Math.floor(ms / 60000);
  var s = Math.floor((ms % 60000) / 1000);
  return m + 'm ' + s + 's';
}

function formatTime(date) {
  var d = new Date(date);
  var now = new Date();
  var diff = now - d;
  if (diff < 60000) return 'just now';
  if (diff < 3600000) return Math.floor(diff / 60000) + 'm ago';
  if (diff < 86400000) return Math.floor(diff / 3600000) + 'h ago';
  return d.toLocaleDateString();
}

function loadChatHistory(executionID) {
  return fetch('/api/executions/' + executionID + '/chat')
    .then(function(res) { return res.json(); })
    .then(function(data) {
      if (data.ok && data.data) {
        renderConversation(data.data);
        var msgs = data.data.messages;
        var isEmpty = !msgs || msgs.length === 0;
        var welcomeShown = false;
        if (isEmpty && data.data.template_id && state.mode !== 'view') {
          var tmpl = findTemplateByID(data.data.template_id);
          if (tmpl) { showAgentWelcome(tmpl); welcomeShown = true; }
        }
        // Re-show thinking placeholder if a response is in flight (renderConversation wipes the DOM)
        var endedFailed = data.data.state === 'failed' || data.data.state === 'dead_letter';
        if (endedFailed) {
          // A run that already failed gets no live events: show why it
          // stopped instead of a "Starting up" that never ends.
          _removeConnecting();
          showStoredFailure(data.data.error);
        } else if (state.awaitingResponse) {
          _showThinkingPlaceholder();
        } else if (isEmpty && !welcomeShown) {
          // Container ended up blank — restore connecting indicator until SSE tells us the state
          _showConnecting('Starting up…');
        }
        return data.data;
      }
      return null;
    })
    .catch(function(err) {
      appendErrorMessage('Failed to load conversation: ' + err.message);
      return null;
    });
}

function renderConversation(data) {
  if (!data) return;
  var container = document.getElementById('message-container');
  container.innerHTML = '';
  if (data.messages && Array.isArray(data.messages)) {
    for (var i = 0; i < data.messages.length; i++) {
      renderMessage(data.messages[i]);
    }
  }
  if (data.pending_gate) {
    handleGate({ payload: data.pending_gate });
  }
  if (data.template_id) {
    state.templateID = data.template_id;
    state.templateName = data.template_id;
  }
  if (data.mode) {
    state.mode = data.mode;
  }
  if (data.state) {
    state.currentState = data.state;
  }
  var modeEl = document.getElementById('input-mode');
  var input = document.getElementById('chat-input');
  var sendBtn = document.getElementById('send-btn');
  if (state.mode === 'view') {
    input.disabled = true;
    sendBtn.disabled = true;
    modeEl.textContent = 'Read-only';
  } else if (state.mode === 'continue') {
    if (!state.justContinued && state.currentState === 'completed' && data.has_session) {
      // Session preserved on cold page-load — show restore card, lock input until restored.
      // Skip this if we just completed a continuation (justContinued=true) so the restore
      // card doesn't reappear after a successful follow-up.
      var msgCount = data.messages ? data.messages.length : null;
      showRestoreCard(msgCount);
    } else {
      // Continuation just completed, replay mode, or in-progress — enable input directly.
      input.disabled = false;
      sendBtn.disabled = false;
      if (state.currentState === 'completed') {
        showContinueDivider();
      }
    }
  } else if (state.mode === 'steer') {
    input.disabled = false;
    sendBtn.disabled = false;
    modeEl.textContent = 'Steering';
  } else if (state.mode === 'gate') {
    input.disabled = true;
    sendBtn.disabled = true;
    modeEl.textContent = 'Awaiting approval';
  }
  if (data.state) {
    state.currentState = data.state;
  }
  renderStatusBar({ payload: { state: state.currentState || 'received' } });
  scrollToBottom();
}

function renderMessage(msg) {
  if (!msg) return;
  if (msg.message_id) {
    state.renderedMessageIDs[msg.message_id] = true;
  }
  var container = document.getElementById('message-container');
  var role = msg.role || 'assistant';
  var row = document.createElement('div');
  row.className = 'message-row ' + role;
  var roleLabel = document.createElement('div');
  roleLabel.className = 'message-role-label';
  roleLabel.textContent = role === 'user' ? 'You' : role.charAt(0).toUpperCase() + role.slice(1);
  row.appendChild(roleLabel);
  var bubble = document.createElement('div');
  bubble.className = 'message-bubble ' + role;
  if (role === 'assistant') {
    bubble.innerHTML = renderMarkdown(msg.content || '');
  } else {
    bubble.textContent = msg.content || '';
  }
  row.appendChild(bubble);
  container.appendChild(row);
  if (msg.tool_calls && Array.isArray(msg.tool_calls)) {
    for (var i = 0; i < msg.tool_calls.length; i++) {
      renderToolCall(msg.tool_calls[i]);
    }
  }
  if (msg.gate_action) {
    renderApprovalCard(msg.gate_action);
  }
  if (role === 'assistant' && msg.content) {
    attachArtifactChips(row, msg.content, false);
  }
}

function renderToolCall(tc) {
  if (!tc) return;
  var container = document.getElementById('message-container');
  var badge = document.createElement('div');
  badge.className = 'tool-badge done';
  badge.id = 'tool-hist-' + (tc.tool_id || Date.now());

  var name = tc.tool_name || 'tool';
  var args = tc.args || '';
  var result = tc.result || '';
  var dur = tc.duration_ms;
  var success = tc.success !== false;

  var icon = document.createElement('span');
  icon.className = 'tool-icon ' + toolIconClass(name);
  badge.appendChild(icon);

  var nameSpan = document.createElement('span');
  nameSpan.className = 'tool-name';
  nameSpan.textContent = escapeHtml(name);
  badge.appendChild(nameSpan);

  if (args) {
    var argsSpan = document.createElement('span');
    argsSpan.className = 'tool-args-summary';
    var truncated = args;
    if (truncated.length > 60) truncated = truncated.substring(0, 60) + '...';
    argsSpan.textContent = escapeHtml(truncated);
    badge.appendChild(argsSpan);
  }

  var statusSpan = document.createElement('span');
  statusSpan.className = 'tool-status ' + (success ? 'success' : 'error');
  badge.appendChild(statusSpan);

  if (dur) {
    var durSpan = document.createElement('span');
    durSpan.className = 'tool-duration';
    durSpan.textContent = formatDuration(dur);
    badge.appendChild(durSpan);
  }

  var toolID = badge.id;
  var expanded = false;
  badge.addEventListener('click', function() {
    if (!expanded) {
      badge.classList.add('expanded');
      expanded = true;
      var dc = document.createElement('div');
      dc.className = 'tool-detail-container';
      if (args) {
        var aDiv = document.createElement('div');
        aDiv.className = 'tool-detail';
        var aLabel = document.createElement('div');
        aLabel.className = 'detail-label';
        aLabel.textContent = 'Args';
        aDiv.appendChild(aLabel);
        var aPre = document.createElement('pre');
        var aCode = document.createElement('code');
        aCode.textContent = args;
        aPre.appendChild(aCode);
        aDiv.appendChild(aPre);
        dc.appendChild(aDiv);
      }
      if (result) {
        var rDiv = document.createElement('div');
        rDiv.className = 'tool-detail';
        var rLabel = document.createElement('div');
        rLabel.className = 'detail-label';
        rLabel.textContent = 'Result';
        rDiv.appendChild(rLabel);
        var rPre = document.createElement('pre');
        var rCode = document.createElement('code');
        rCode.textContent = result;
        rPre.appendChild(rCode);
        rDiv.appendChild(rPre);
        dc.appendChild(rDiv);
      }
      badge.appendChild(dc);
    } else {
      badge.classList.remove('expanded');
      expanded = false;
      var dc = badge.querySelector('.tool-detail-container');
      if (dc) dc.remove();
    }
  });

  container.appendChild(badge);
}

function renderApprovalCard(gate) {
  if (!gate) return;
  var container = document.getElementById('message-container');
  var card = document.createElement('div');
  card.className = 'approval-card';
  card.id = 'gate-' + (gate.permission_id || 'hist');
  var title = gate.title || 'Action';
  var decision = gate.decision || 'resolved';
  card.innerHTML = '<div class="ac-resolved">' +
    '<span class="' + (decision === 'approved' ? 'approved' : 'rejected') + '">' +
    (decision === 'approved' ? '✓ Approved' : '✗ Rejected') +
    ' — ' + escapeHtml(title) + '</span></div>';
  container.appendChild(card);
}

function renderStatusBar(data) {
  if (!data || !data.payload) return;
  var s = data.payload.state || 'received';
  state.currentState = s;
  var dot = document.getElementById('state-dot');
  var text = document.getElementById('state-text');
  dot.className = 'state-dot ' + s;
  text.textContent = s.replace(/_/g, ' ');
  var ti = document.getElementById('template-info');
  if (state.templateName) {
    ti.textContent = state.templateName;
  }
}

function startTimer() {
  stopTimer();
  state.timerInterval = setInterval(function() {
    if (state.startTime) {
      var elapsed = Date.now() - state.startTime;
      document.getElementById('duration').textContent = formatDuration(elapsed);
    }
  }, 200);
}

function stopTimer() {
  if (state.timerInterval) {
    clearInterval(state.timerInterval);
    state.timerInterval = null;
  }
}

function scrollToBottom() {
  var container = document.getElementById('message-container');
  requestAnimationFrame(function() {
    container.scrollTop = container.scrollHeight;
  });
}

function handleInput(e) {
  var el = e.target;
  el.style.height = 'auto';
  el.style.height = Math.min(el.scrollHeight, 160) + 'px';
}

function handleKeydown(e) {
  var isMeta = e.metaKey || e.ctrlKey;
  if (isMeta && e.key === 'Enter') {
    e.preventDefault();
    sendMessage(document.getElementById('chat-input').value);
    return;
  }
  if (isMeta && e.key === '.') {
    e.preventDefault();
    stopGeneration();
    return;
  }
  if (isMeta && e.key === 'k') {
    e.preventDefault();
    showTemplatePicker();
    return;
  }
  if (isMeta && e.shiftKey && e.key === 'N') {
    e.preventDefault();
    showTemplatePicker();
    return;
  }
  if (e.key === 'Escape') {
    closeAllModals();
    canvasClose();
    var expanded = document.querySelectorAll('.tool-badge.expanded');
    for (var i = 0; i < expanded.length; i++) {
      expanded[i].classList.remove('expanded');
    }
    return;
  }
  if (e.key === '?' && !e.target.closest('textarea')) {
    toggleShortcutsHelp();
    return;
  }
  if (e.key === 'ArrowUp' && !e.target.closest('textarea')) {
    e.preventDefault();
    navigateSidebar(-1);
    return;
  }
  if (e.key === 'ArrowDown' && !e.target.closest('textarea')) {
    e.preventDefault();
    navigateSidebar(1);
    return;
  }
  if (e.key === 'Enter' && document.querySelector('.sidebar-nav-focus')) {
    var focused = document.querySelector('.sidebar-nav-focus');
    if (focused) { focused.click(); }
    return;
  }
}

function showTemplatePicker() {
  var modal = document.getElementById('template-picker-modal');
  modal.classList.add('open');
  var body = document.getElementById('template-picker-body');
  if (TEMPLATES_DATA && TEMPLATES_DATA.length > 0) {
    renderTemplateGrid(body, TEMPLATES_DATA);
  } else {
    body.innerHTML = '<div style="color:var(--text-muted);text-align:center;padding:24px">No templates available</div>';
  }
}

function renderTemplateGrid(container, templates) {
  var grid = document.createElement('div');
  grid.className = 'template-grid';
  for (var i = 0; i < templates.length; i++) {
    var t = templates[i];
    var card = document.createElement('div');
    card.className = 'template-card';
    var desc = t.Description || t.description || '';
    var name = t.Name || t.name || t.ID || t.id || 'Unknown';
    var version = t.Version || t.version || '';
    var strategy = t.Strategy || t.sandbox_strategy || 'pool';
    var id = t.ID || t.id || '';
    var templateID = id;
    card.innerHTML = '<div class="tc-name">' + escapeHtml(name) + '</div>' +
      (version ? '<div class="tc-version">v' + escapeHtml(version) + '</div>' : '') +
      '<div class="tc-strategy">' + escapeHtml(strategy) + '</div>' +
      (desc ? '<div class="tc-desc">' + escapeHtml(desc) + '</div>' : '') +
      '<div class="tc-modes">' +
      '<button class="tc-mode-btn" data-mode="explore">Explore</button>' +
      '<button class="tc-mode-btn" data-mode="assist">Case Assist</button>' +
      '<button class="tc-mode-btn" data-mode="invoke">Invoke</button>' +
      '</div>';
    card.querySelectorAll('.tc-mode-btn').forEach(function(btn) {
      var capturedID = templateID;
      btn.addEventListener('click', function(e) {
        e.stopPropagation();
        var mode = this.getAttribute('data-mode');
        createNewChat(capturedID, mode);
      });
    });
    grid.appendChild(card);
  }
  container.innerHTML = '';
  container.appendChild(grid);
}

function createNewChat(templateID, mode) {
  closeAllModals();
  var params = {};
  fetch('/api/invoke', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({
      template_id: templateID,
      params: params,
      trigger_source: mode
    })
  })
  .then(function(res) { return res.json(); })
  .then(function(data) {
    if (data.ok && data.data) {
      var execID = data.data.execution_id;
      window.location.href = '/chat/' + execID;
    } else {
      appendErrorMessage(data.error || 'Failed to create chat');
    }
  })
  .catch(function(err) {
    appendErrorMessage('Network error: ' + err.message);
  });
}

function closeAllModals() {
  document.getElementById('template-picker-modal').classList.remove('open');
  document.getElementById('keyboard-shortcuts-help').classList.remove('open');
}

function toggleShortcutsHelp() {
  var modal = document.getElementById('keyboard-shortcuts-help');
  modal.classList.toggle('open');
}

function loadSidebar() {
  var list = document.getElementById('sidebar-list');
  list.innerHTML = '';
  if (RECENT_EXECUTIONS && RECENT_EXECUTIONS.length > 0) {
    renderSidebar(list, RECENT_EXECUTIONS);
    return;
  }
  fetch('/api/executions/pending')
    .then(function(res) { return res.json(); })
    .then(function(data) {
      if (data.ok && data.data) {
        renderSidebar(list, data.data);
      }
    })
    .catch(function() {});
}

function renderSidebar(container, execs) {
  var groups = { today: [], yesterday: [], earlier: [] };
  var now = new Date();
  var todayStart = new Date(now.getFullYear(), now.getMonth(), now.getDate());
  var yesterdayStart = new Date(todayStart);
  yesterdayStart.setDate(yesterdayStart.getDate() - 1);
  for (var i = 0; i < execs.length; i++) {
    var ex = execs[i];
    var createdAt = ex.CreatedAt || ex.created_at || ex.UpdatedAt || ex.updated_at || '';
    var d = new Date(createdAt);
    var group = d >= todayStart ? 'today' : d >= yesterdayStart ? 'yesterday' : 'earlier';
    groups[group].push(ex);
  }
  var labels = { today: 'Today', yesterday: 'Yesterday', earlier: 'Earlier' };
  var keys = ['today', 'yesterday', 'earlier'];
  for (var k = 0; k < keys.length; k++) {
    var key = keys[k];
    var items = groups[key];
    if (items.length === 0) continue;
    var groupDiv = document.createElement('div');
    groupDiv.className = 'sidebar-group';
    var title = document.createElement('div');
    title.className = 'sidebar-group-title';
    title.textContent = labels[key];
    groupDiv.appendChild(title);
    for (var j = 0; j < items.length; j++) {
      var ex = items[j];
      var item = document.createElement('button');
      item.className = 'sidebar-item';
      var exID = ex.ID || ex.id || ex.execution_id || '';
      var templateName = ex.TemplateID || ex.template_id || ex.TemplateName || '';
      var titleText = ex.Name || ex.name || templateName || exID;
      var timeStr = ex.CreatedAt || ex.created_at || ex.UpdatedAt || ex.updated_at || '';
      var stateVal = ex.State || ex.state || '';
      var isActive = exID === state.executionID;
      if (isActive) item.classList.add('active');
      var dotClass = 'pulsing-dot';
      var isTerminal = stateVal === 'completed' || stateVal === 'failed' || stateVal === 'rejected' || stateVal === 'dead_letter';
      var isContinuable = ex.SessionPath || ex.session_path || '';
      if (stateVal === 'executing') {
        item.innerHTML = '<span class="' + dotClass + '"></span><span class="item-title">' + escapeHtml(titleText) + '</span>' +
          '<span class="item-time">' + formatTime(timeStr) + '</span>';
      } else if (isTerminal && isContinuable) {
        item.innerHTML = '<span class="item-title">' + escapeHtml(titleText) + '</span>' +
          '<span class="continue-icon">\u21A9</span>' +
          '<span class="item-time">' + formatTime(timeStr) + '</span>';
      } else {
        item.innerHTML = '<span class="item-title">' + escapeHtml(titleText) + '</span>' +
          '<span class="item-time">' + formatTime(timeStr) + '</span>';
      }
      item.addEventListener('click', function(id) {
        return function() {
          if (id && id !== state.executionID) {
            window.location.href = '/chat/' + id;
          }
        };
      }(exID));
      groupDiv.appendChild(item);
    }
    container.appendChild(groupDiv);
  }
}

function updateSidebarState() {
  var items = document.querySelectorAll('.sidebar-item');
  for (var i = 0; i < items.length; i++) {
    items[i].classList.remove('active');
  }
}

var sidebarNavIndex = -1;
function navigateSidebar(dir) {
  var items = document.querySelectorAll('.sidebar-item');
  if (items.length === 0) return;
  var currentIdx = -1;
  for (var i = 0; i < items.length; i++) {
    if (items[i].classList.contains('sidebar-nav-focus')) {
      currentIdx = i;
      items[i].classList.remove('sidebar-nav-focus');
      break;
    }
  }
  if (currentIdx === -1) {
    currentIdx = (dir === 1) ? 0 : items.length - 1;
  } else {
    currentIdx += dir;
    if (currentIdx < 0) currentIdx = items.length - 1;
    if (currentIdx >= items.length) currentIdx = 0;
  }
  items[currentIdx].classList.add('sidebar-nav-focus');
  items[currentIdx].scrollIntoView({ block: 'nearest' });
  items[currentIdx].focus();
}

function continueExecution(executionID) {
  if (!executionID) return;
  fetch('/api/executions/' + executionID + '/continue', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ message: '' })
  }).then(function() {});
}

/* ============================================================
   Artifact Canvas
   ============================================================ */

function _langToExt(lang) {
  var map = {
    python: 'py', javascript: 'js', typescript: 'ts', java: 'java',
    go: 'go', rust: 'rs', cpp: 'cpp', c: 'c', ruby: 'rb',
    bash: 'sh', shell: 'sh', zsh: 'sh', sql: 'sql', css: 'css',
    html: 'html', json: 'json', yaml: 'yml', yml: 'yml',
    markdown: 'md', xml: 'xml', dockerfile: 'dockerfile'
  };
  return map[lang] || lang;
}

function detectArtifacts(rawText) {
  if (!rawText) return [];
  var artifacts = [];
  var re = /```(\w+)?\n([\s\S]*?)```/g;
  var match;
  while ((match = re.exec(rawText)) !== null) {
    var lang = (match[1] || '').toLowerCase().trim();
    var code = match[2];
    if (!code.trim()) continue;
    if (lang === 'html' || lang === 'htm') {
      artifacts.push({ type: 'html', lang: lang, content: code, title: 'Preview.html' });
    } else if (lang) {
      artifacts.push({ type: 'code', lang: lang, content: code.trim(), title: 'snippet.' + _langToExt(lang) });
    } else {
      artifacts.push({ type: 'code', lang: 'text', content: code.trim(), title: 'snippet.txt' });
    }
  }
  // File path references: /home/agent/output/filename.ext
  var fileRe = /\/home\/agent\/(?:output|workspace|work)\/([^\s\)\]'"`,]+\.(html?|py|js|ts|css|md|json|csv|xml|yaml|yml|sh|txt|sql))\b/gi;
  var fileMatch;
  var seenFiles = {};
  while ((fileMatch = fileRe.exec(rawText)) !== null) {
    var fname = fileMatch[1];
    if (seenFiles[fname]) continue;
    seenFiles[fname] = true;
    artifacts.push({ type: 'file-ref', title: fname, _path: fname });
  }

  // No code blocks — check if message is a markdown document
  if (artifacts.length === 0) {
    var hasHeading = /^#{1,3} /m.test(rawText);
    var hasTable   = /\|.+\|.+\|/.test(rawText);
    var hasList    = /^[ \t]*[-*+] /m.test(rawText);
    if (hasHeading && (hasTable || hasList) && rawText.length > 400) {
      artifacts.push({ type: 'md', content: rawText, title: 'Document.md' });
    }
  }
  return artifacts;
}

function makeArtifactChip(artifact) {
  var icons = { md: '📄', html: '🌐', code: '💻', pdf: '📋' };
  var chip = document.createElement('div');
  chip.className = 'artifact-chip';
  var badge = document.createElement('span');
  badge.className = 'artifact-chip-badge artifact-chip-badge-' + artifact.type;
  badge.textContent = artifact.type.toUpperCase();
  var name = document.createElement('span');
  name.className = 'artifact-chip-name';
  name.textContent = (icons[artifact.type] || '📎') + ' ' + artifact.title;
  var arrow = document.createElement('span');
  arrow.className = 'artifact-chip-arrow';
  arrow.textContent = '→';
  chip.appendChild(badge);
  chip.appendChild(name);
  chip.appendChild(arrow);
  var art = artifact;
  chip.addEventListener('click', function() {
    document.querySelectorAll('.artifact-chip').forEach(function(c) { c.classList.remove('active'); });
    chip.classList.add('active');
    canvasOpen(art);
  });
  return chip;
}

function attachArtifactChips(row, rawText, autoOpen) {
  if (!rawText) return;
  var artifacts = detectArtifacts(rawText);
  if (artifacts.length === 0) return;
  for (var i = 0; i < artifacts.length; i++) {
    row.appendChild(makeArtifactChip(artifacts[i]));
  }
  if (autoOpen && artifacts[0].type !== 'pdf') {
    var chips = row.querySelectorAll('.artifact-chip');
    if (chips[0]) chips[0].classList.add('active');
    canvasOpen(artifacts[0]);
  }
}

function canvasOpen(artifact) {
  _canvasArtifact = artifact;

  var badge = document.getElementById('canvas-badge');
  badge.textContent = artifact.type.toUpperCase();
  badge.className = 'canvas-type-badge canvas-type-' + artifact.type;
  document.getElementById('canvas-title').textContent = artifact.title;

  var newTabBtn = document.getElementById('canvas-newtab-btn');
  if (newTabBtn) newTabBtn.style.display = artifact.type === 'html' ? '' : 'none';

  var contentEl = document.getElementById('canvas-content');
  contentEl.innerHTML = '';

  if (artifact.type === 'file-ref') {
    _fetchAndOpenFile(artifact);
    return;
  }

  if (artifact.type === 'md') {
    var div = document.createElement('div');
    div.className = 'canvas-md-render';
    div.innerHTML = renderMarkdown(artifact.content);
    contentEl.appendChild(div);
  } else if (artifact.type === 'html') {
    var frame = document.createElement('iframe');
    frame.className = 'canvas-html-frame';
    frame.sandbox = 'allow-scripts allow-same-origin';
    frame.srcdoc = artifact.content;
    contentEl.appendChild(frame);
  } else if (artifact.type === 'code') {
    _canvasRenderCode(contentEl, artifact);
  } else if (artifact.type === 'pdf') {
    _canvasRenderPdf(contentEl, artifact);
  }

  document.querySelector('.chat-layout').classList.add('canvas-open');
}

function _extToCanvasType(ext) {
  ext = (ext || '').toLowerCase().replace(/^\./, '');
  if (ext === 'html' || ext === 'htm') return 'html';
  if (ext === 'md' || ext === 'markdown') return 'md';
  if (ext === 'pdf') return 'pdf';
  return 'code';
}

function _extToLang(ext) {
  var map = { py: 'python', js: 'javascript', ts: 'typescript', go: 'go',
    rb: 'ruby', sh: 'bash', sql: 'sql', css: 'css', json: 'json',
    yaml: 'yaml', yml: 'yaml', xml: 'xml' };
  ext = (ext || '').toLowerCase().replace(/^\./, '');
  return map[ext] || ext || 'text';
}

function _fetchAndOpenFile(fileRefArtifact) {
  if (!state.executionID) return;
  var fname = fileRefArtifact._path;
  var contentEl = document.getElementById('canvas-content');
  contentEl.innerHTML = '<div class="canvas-empty-state"><div class="canvas-empty-icon" style="animation:spin 0.8s linear infinite;display:inline-block">↺</div><div class="canvas-empty-text">Loading ' + escapeHtml(fname) + '…</div></div>';
  document.querySelector('.chat-layout').classList.add('canvas-open');

  fetch('/api/executions/' + state.executionID + '/files/' + encodeURIComponent(fname))
    .then(function(res) {
      if (!res.ok) throw new Error('HTTP ' + res.status);
      return res.text();
    })
    .then(function(content) {
      var ext = fname.split('.').pop();
      var type = _extToCanvasType(ext);
      var lang = _extToLang(ext);
      var resolved = { type: type, lang: lang, content: content, title: fname };
      _canvasArtifact = resolved;
      // Re-render now that we have content
      document.getElementById('canvas-badge').textContent = type.toUpperCase();
      document.getElementById('canvas-badge').className = 'canvas-type-badge canvas-type-' + type;
      document.getElementById('canvas-title').textContent = fname;
      var newTabBtn = document.getElementById('canvas-newtab-btn');
      if (newTabBtn) newTabBtn.style.display = type === 'html' ? '' : 'none';
      contentEl.innerHTML = '';
      if (type === 'html') {
        var frame = document.createElement('iframe');
        frame.className = 'canvas-html-frame';
        frame.sandbox = 'allow-scripts allow-same-origin';
        frame.srcdoc = content;
        contentEl.appendChild(frame);
      } else if (type === 'md') {
        var div = document.createElement('div');
        div.className = 'canvas-md-render';
        div.innerHTML = renderMarkdown(content);
        contentEl.appendChild(div);
      } else {
        _canvasRenderCode(contentEl, resolved);
      }
    })
    .catch(function(err) {
      contentEl.innerHTML = '<div class="canvas-empty-state"><div class="canvas-empty-text" style="color:var(--error)">Could not load file: ' + escapeHtml(err.message) + '</div></div>';
    });
}

function _canvasRenderCode(container, artifact) {
  var wrap = document.createElement('div');
  wrap.className = 'canvas-code-wrap';

  var toolbar = document.createElement('div');
  toolbar.className = 'canvas-code-toolbar';

  var langBadge = document.createElement('span');
  langBadge.className = 'canvas-code-lang';
  langBadge.textContent = artifact.lang || 'text';
  toolbar.appendChild(langBadge);

  var copyBtn = document.createElement('button');
  copyBtn.className = 'canvas-code-copy';
  copyBtn.textContent = 'Copy code';
  var capturedContent = artifact.content;
  copyBtn.addEventListener('click', function() {
    navigator.clipboard.writeText(capturedContent).then(function() {
      copyBtn.textContent = '✓ Copied';
      copyBtn.classList.add('copied');
      setTimeout(function() { copyBtn.textContent = 'Copy code'; copyBtn.classList.remove('copied'); }, 2000);
    });
  });
  toolbar.appendChild(copyBtn);

  var pre = document.createElement('pre');
  var code = document.createElement('code');
  code.textContent = artifact.content;
  try {
    if (artifact.lang && artifact.lang !== 'text') {
      code.innerHTML = hljs.highlight(artifact.content, { language: artifact.lang }).value;
    } else {
      code.innerHTML = hljs.highlightAuto(artifact.content).value;
    }
    code.classList.add('hljs');
  } catch(e) {}
  pre.appendChild(code);

  wrap.appendChild(toolbar);
  wrap.appendChild(pre);
  container.appendChild(wrap);
}

function _canvasRenderPdf(container, artifact) {
  var card = document.createElement('div');
  card.className = 'canvas-pdf-card';
  card.innerHTML =
    '<div class="canvas-pdf-icon">📄</div>' +
    '<div class="canvas-pdf-name">' + escapeHtml(artifact.title) + '</div>' +
    '<div class="canvas-pdf-meta">' + escapeHtml(artifact.size || 'PDF Document') + '</div>';
  var dlBtn = document.createElement('button');
  dlBtn.className = 'restore-btn';
  dlBtn.style.cssText = 'margin-top:8px';
  dlBtn.innerHTML = '<span class="btn-icon">↓</span> Download';
  dlBtn.addEventListener('click', canvasDownload);
  card.appendChild(dlBtn);
  container.appendChild(card);
}

function canvasClose() {
  var layout = document.querySelector('.chat-layout');
  if (layout) layout.classList.remove('canvas-open');
}

function canvasCopy() {
  if (!_canvasArtifact || !_canvasArtifact.content) return;
  navigator.clipboard.writeText(_canvasArtifact.content).then(function() {
    var btn = document.getElementById('canvas-copy-btn');
    if (!btn) return;
    var orig = btn.textContent;
    btn.textContent = '✓';
    setTimeout(function() { btn.textContent = orig; }, 2000);
  });
}

function canvasDownload() {
  if (!_canvasArtifact) return;
  var blob = new Blob([_canvasArtifact.content || ''], { type: 'text/plain' });
  var a = document.createElement('a');
  a.href = URL.createObjectURL(blob);
  a.download = _canvasArtifact.title || 'artifact';
  a.click();
}

function canvasNewTab() {
  if (!_canvasArtifact || _canvasArtifact.type !== 'html') return;
  var w = window.open('', '_blank');
  if (w) { w.document.write(_canvasArtifact.content); w.document.close(); }
}

(function() {
  var handle = document.getElementById('canvas-resize-handle');
  var panel  = document.getElementById('canvas-panel');
  if (!handle || !panel) return;

  var startX, startWidth;

  handle.addEventListener('mousedown', function(e) {
    e.preventDefault();
    startX     = e.clientX;
    startWidth = panel.getBoundingClientRect().width;
    panel.classList.add('resizing');
    document.addEventListener('mousemove', onMove);
    document.addEventListener('mouseup',   onUp);
  });

  function onMove(e) {
    var dx       = startX - e.clientX; // drag left → wider
    var newWidth = Math.max(280, Math.min(window.innerWidth * 0.85, startWidth + dx));
    document.documentElement.style.setProperty('--canvas-width', newWidth + 'px');
  }

  function onUp() {
    panel.classList.remove('resizing');
    document.removeEventListener('mousemove', onMove);
    document.removeEventListener('mouseup',   onUp);
  }
})();

/* ============================================================
   Agent Welcome Screen
   ============================================================ */

function findTemplateByID(id) {
  if (!TEMPLATES_DATA || !id) return null;
  for (var i = 0; i < TEMPLATES_DATA.length; i++) {
    var t = TEMPLATES_DATA[i];
    if ((t.ID || t.id) === id) return t;
  }
  return null;
}

function _formatModel(raw) {
  if (!raw) return '';
  // "openrouter/anthropic/claude-haiku-4.5" → "claude haiku 4.5"
  var parts = raw.split('/');
  var model = parts[parts.length - 1];
  return model.replace(/-/g, ' ');
}

function _formatDataSource(src) {
  if (!src) return src;
  // "/home/agent/knowledge-base" → "Knowledge Base"
  var base = src.split('/').pop();
  return base.replace(/[-_]/g, ' ').replace(/\b\w/g, function(c) { return c.toUpperCase(); });
}

function showAgentWelcome(tmpl) {
  var container = document.getElementById('message-container');
  dismissAgentWelcome();

  var name = tmpl.Name || tmpl.name || '';
  var desc = tmpl.Description || tmpl.description || '';
  var params = tmpl.Params || tmpl.params || null;
  var examples = tmpl.Examples || tmpl.examples || [];
  var model = tmpl.Model || tmpl.model || '';
  var tools = tmpl.Tools || tmpl.tools || [];
  var dataSources = tmpl.DataSources || tmpl.data_sources || [];

  var card = document.createElement('div');
  card.className = 'agent-welcome';
  card.id = 'agent-welcome';

  var header = document.createElement('div');
  header.className = 'aw-header';
  var nameEl = document.createElement('div');
  nameEl.className = 'aw-name';
  nameEl.textContent = name;
  header.appendChild(nameEl);
  if (desc) {
    var descEl = document.createElement('div');
    descEl.className = 'aw-desc';
    descEl.textContent = desc;
    header.appendChild(descEl);
  }
  card.appendChild(header);

  if (params && typeof params === 'object' && Object.keys(params).length > 0) {
    var sec = document.createElement('div');
    sec.className = 'aw-section';
    var lbl = document.createElement('div');
    lbl.className = 'aw-section-label';
    lbl.textContent = 'Parameters';
    sec.appendChild(lbl);
    var paramsList = document.createElement('div');
    paramsList.className = 'aw-params';
    var paramKeys = Object.keys(params);
    for (var i = 0; i < paramKeys.length; i++) {
      var key = paramKeys[i];
      var pdef = params[key] || {};
      var pdesc = pdef.description || pdef.Description || '';
      var row = document.createElement('div');
      row.className = 'aw-param';
      var keySpan = document.createElement('span');
      keySpan.className = 'aw-param-name';
      keySpan.textContent = key;
      row.appendChild(keySpan);
      if (pdesc) {
        var descSpan = document.createElement('span');
        descSpan.className = 'aw-param-desc';
        descSpan.textContent = pdesc;
        row.appendChild(descSpan);
      }
      paramsList.appendChild(row);
    }
    sec.appendChild(paramsList);
    card.appendChild(sec);
  }

  // Capabilities row: model + tools + data sources
  var hasCapabilities = model || (tools && tools.length > 0) || (dataSources && dataSources.length > 0);
  if (hasCapabilities) {
    var capSec = document.createElement('div');
    capSec.className = 'aw-section';
    var capLbl = document.createElement('div');
    capLbl.className = 'aw-section-label';
    capLbl.textContent = 'Capabilities';
    capSec.appendChild(capLbl);
    var chips = document.createElement('div');
    chips.className = 'aw-caps';
    if (model) {
      var mc = document.createElement('span');
      mc.className = 'aw-cap aw-cap-model';
      mc.textContent = _formatModel(model);
      chips.appendChild(mc);
    }
    for (var ti = 0; ti < tools.length; ti++) {
      var tc = document.createElement('span');
      tc.className = 'aw-cap aw-cap-tool';
      tc.textContent = tools[ti];
      chips.appendChild(tc);
    }
    for (var di = 0; di < dataSources.length; di++) {
      var dc = document.createElement('span');
      dc.className = 'aw-cap aw-cap-source';
      dc.textContent = _formatDataSource(dataSources[di]);
      chips.appendChild(dc);
    }
    capSec.appendChild(chips);
    card.appendChild(capSec);
  }

  if (examples && examples.length > 0) {
    var sec2 = document.createElement('div');
    sec2.className = 'aw-section';
    var lbl2 = document.createElement('div');
    lbl2.className = 'aw-section-label';
    lbl2.textContent = 'Try an example';
    sec2.appendChild(lbl2);
    var exList = document.createElement('div');
    exList.className = 'aw-examples';
    for (var j = 0; j < examples.length; j++) {
      (function(text) {
        var btn = document.createElement('button');
        btn.className = 'aw-example';
        btn.textContent = text;
        btn.addEventListener('click', function() {
          dismissAgentWelcome();
          sendMessage(text);
        });
        exList.appendChild(btn);
      })(examples[j]);
    }
    sec2.appendChild(exList);
    card.appendChild(sec2);
  }

  container.appendChild(card);
}

function dismissAgentWelcome() {
  var card = document.getElementById('agent-welcome');
  if (card) card.remove();
}

/* ============================================================
   Initialization
   ============================================================ */

/* A workstream lead sits "completed" between turns and runs again whenever it
   is woken. The page connects its live stream only on load, so a turn that
   starts afterwards would show nothing until it ended. Watch the state and,
   when a new turn begins, reload the conversation and follow it live. */
function followResumedTurns(executionID) {
  var busy = false;
  setInterval(function() {
    if (busy || document.hidden || state.restoring) return;
    var settled = state.currentState === 'completed' || state.currentState === 'failed' || !state.eventSource;
    if (!settled) return;
    busy = true;
    fetch('/api/executions/' + executionID + '/chat')
      .then(function(res) { return res.json(); })
      .then(function(body) {
        var d = body && body.ok ? body.data : null;
        if (!d || d.state !== 'executing') return;
        // Skip the relay's old log: the conversation is loaded from history.
        return loadChatHistory(executionID).then(function() {
          state.currentState = 'executing';
          connectSSE(executionID, true);
        });
      })
      .catch(function() {})
      .then(function() { busy = false; });
  }, 3000);
}

function init() {
  var input = document.getElementById('chat-input');
  var sendBtn = document.getElementById('send-btn');
  var stopBtn = document.getElementById('stop-btn');
  var chatInput = document.getElementById('chat-input');

  if (EXECUTION_ID) {
    state.executionID = EXECUTION_ID;
    followResumedTurns(EXECUTION_ID);
    _showConnecting('Connecting…');
    loadChatHistory(EXECUTION_ID).then(function(data) {
      var isTerminal = data && (data.state === 'completed' || data.state === 'failed' || data.state === 'dead_letter');
      // Don't connect SSE for completed/failed sessions on page load — the restore
      // card handles its own SSE connection when the user clicks "Restore Context".
      // Connecting here would replay execution_complete and override the restore card.
      if (data && !isTerminal) {
        connectSSE(EXECUTION_ID);
      }
    });
  } else {
    state.mode = 'new';
    document.getElementById('chat-input').disabled = false;
    document.getElementById('send-btn').disabled = true;
    var modeEl = document.getElementById('input-mode');
    if (modeEl) modeEl.textContent = 'Select a template to begin';
    showTemplatePicker();
  }

  loadSidebar();

  chatInput.addEventListener('input', handleInput);
  chatInput.addEventListener('keydown', function(e) {
    if (e.key === 'Enter' && !e.shiftKey) {
      e.preventDefault();
      sendMessage(chatInput.value);
    }
  });

  sendBtn.addEventListener('click', function() {
    sendMessage(chatInput.value);
  });

  stopBtn.addEventListener('click', stopGeneration);

  document.addEventListener('keydown', handleKeydown);

  document.getElementById('new-chat-btn').addEventListener('click', showTemplatePicker);

  setInterval(loadSidebar, 30000);
  document.getElementById('shortcuts-btn').addEventListener('click', toggleShortcutsHelp);
  document.getElementById('template-picker-close').addEventListener('click', closeAllModals);
  document.getElementById('shortcuts-close').addEventListener('click', closeAllModals);

  document.getElementById('template-picker-modal').addEventListener('click', function(e) {
    if (e.target === this) closeAllModals();
  });
  document.getElementById('keyboard-shortcuts-help').addEventListener('click', function(e) {
    if (e.target === this) closeAllModals();
  });
}

if (document.readyState === 'loading') {
  document.addEventListener('DOMContentLoaded', init);
} else {
  init();
}
