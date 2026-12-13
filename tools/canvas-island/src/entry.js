// The Template Canvas island — the console's THIRD committed bundling seam
// (ADR-0012 canvas amendment, #1077 slice 2; precedents: htmx, #416 code
// island). Everything third-party (@xyflow/react, dagre, React, the YAML
// parser) is frozen by build.sh into a committed IIFE artifact; the
// application's own decisions — projecting the workflow document into
// nodes/edges, mapping tokens.css onto the theme, the toggle and the
// e2e handles — live in hand-written, unbundled static/js/canvas-glue.js
// and call only the API this module exports.
//
// The island is deliberately dumb: it lays out the graph it is handed
// (dagre), renders it (@xyflow/react), and parses YAML text when asked.
// It never fetches, never projects the document, and never persists —
// the canvas is a PROJECTION; the canonical Document stays the YAML text
// the code island holds.
import React from 'react'
import { createRoot } from 'react-dom/client'
import {
  Background,
  Handle,
  MarkerType,
  Position,
  ReactFlow,
  ReactFlowProvider,
} from '@xyflow/react'
import dagre from '@dagrejs/dagre'
import { parse as parseYAMLText, stringify as stringifyYAMLText } from 'yaml'

import '@xyflow/react/dist/style.css'

const NODE_W = 232
const NODE_H = 96

// CardNode — the one presentational component the island owns. The glue
// decides WHAT a card says (title, sublabel, facts); the island decides
// how a card looks. Class names are the styling contract with app.css
// (the app owns colors via ds tokens; the island ships no color literals).
function CardNode({ data }) {
  return (
    <div className="cn-card" data-kind={data.kind || ''}>
      {/* Connection points — without them xyflow renders no edges (the
         edge renderer skips edges whose endpoints have no handle). Visually
         quiet: app.css shrinks and fades them; the smoothstep path still
         terminates at the card edge. */}
      <Handle type="target" position={Position.Left} isConnectable={false} />
      <Handle type="source" position={Position.Right} isConnectable={false} />
      <div className="cn-card-head">
        <span className="cn-title">{data.title}</span>
        {data.sublabel ? <span className="cn-sublabel">{data.sublabel}</span> : null}
      </div>
      {(data.rows || []).map(function (row, i) {
        return (
          <div className="cn-row" key={i}>
            <span className="cn-row-key">{row[0]}</span>
            <span className="cn-row-val">{row[1]}</span>
          </div>
        )
      })}
    </div>
  )
}

const nodeTypes = { card: CardNode }

// layoutGraph positions nodes with dagre (LR). Exported for tests and for
// the glue's empty-state check; mountCanvas calls it internally.
export function layoutGraph(nodes, edges, opts) {
  const o = opts || {}
  const g = new dagre.graphlib.Graph()
  g.setGraph({
    rankdir: o.rankdir || 'LR',
    nodesep: o.nodesep || 24,
    ranksep: o.ranksep || 64,
    marginx: 16,
    marginy: 16,
  })
  g.setDefaultEdgeLabel(function () { return {} })
  nodes.forEach(function (n) {
    g.setNode(n.id, { width: n.width || NODE_W, height: n.height || NODE_H })
  })
  edges.forEach(function (e) {
    g.setEdge(e.source, e.target)
  })
  dagre.layout(g)
  return nodes.map(function (n) {
    const p = g.node(n.id)
    return {
      ...n,
      position: { x: p.x - (p.width || 0) / 2, y: p.y - (p.height || 0) / 2 },
    }
  })
}

function FlowInner({ nodes, edges, onNodeClick }) {
  const laid = layoutGraph(nodes, edges)
  const flowEdges = edges.map(function (e) {
    return {
      ...e,
      type: 'smoothstep',
      markerEnd: { type: MarkerType.ArrowClosed },
    }
  })
  return (
    <ReactFlow
      nodes={laid}
      edges={flowEdges}
      nodeTypes={nodeTypes}
      fitView
      fitViewOptions={{ padding: 0.2 }}
      onNodeClick={function (event, node) {
        if (onNodeClick) onNodeClick(node.id)
      }}
      proOptions={{ hideAttribution: true }}
      nodesDraggable={false}
      nodesConnectable={false}
      elementsSelectable
      zoomOnScroll={false}
      preventScrolling={false}
      minZoom={0.5}
      maxZoom={1.5}
    >
      <Background variant="dots" gap={18} size={1.4} />
    </ReactFlow>
  )
}

function Flow({ nodes, edges, onNodeClick }) {
  return (
    <ReactFlowProvider>
      <FlowInner nodes={nodes} edges={edges} onNodeClick={onNodeClick} />
    </ReactFlowProvider>
  )
}

const instances = new Map()

// mountCanvas(el, {nodes, edges}) — renders the projection into el and
// flips el's data-island-state to "ready" (the sanctioned e2e wait,
// helpers.islandReady). Re-mounts with updateCanvas(el, model) keep the
// same React root — the DOM node is never replaced, so scroll/focus and
// the e2e locator survive re-projections (inspector applies).
export function mountCanvas(el, model, opts) {
  let inst = instances.get(el)
  if (!inst) {
    inst = { root: createRoot(el), model: { nodes: [], edges: [] } }
    instances.set(el, inst)
  }
  inst.model = model
  inst.opts = opts || {}
  inst.root.render(
    <Flow nodes={model.nodes || []} edges={model.edges || []} onNodeClick={inst.opts.onNodeClick} />,
  )
  el.setAttribute('data-island-state', 'ready')
  return inst
}

export function updateCanvas(el, model, opts) {
  return mountCanvas(el, model, opts)
}

export function disposeCanvas(el) {
  const inst = instances.get(el)
  if (!inst) return
  inst.root.unmount()
  instances.delete(el)
  el.setAttribute('data-island-state', 'loading')
}

export function parseYAML(text) {
  return parseYAMLText(text)
}

export function stringifyYAML(value) {
  return stringifyYAMLText(value)
}
