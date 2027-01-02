import React from 'react'
import ReactDOM from 'react-dom/client'
import App from './App'
import { LeavePage } from './LeavePage'
import { relayOAuthResultToOpener } from './lib/oauthbridge'
import './styles.css'

if (window.location.pathname.startsWith('/s/')) {
  const PublicShareApp = React.lazy(() => import('./PublicShareApp').then(m => ({ default: m.PublicShareApp })))
  ReactDOM.createRoot(document.getElementById('root')!).render(
    <React.StrictMode>
      <React.Suspense fallback={<div className="h-screen w-screen bg-[#f4f1e8]" />}>
        <PublicShareApp />
      </React.Suspense>
    </React.StrictMode>
  )
} else if (window.location.pathname === '/leave') {
  // A link of a message, before it is opened. It needs no session and asks the server nothing.
  ReactDOM.createRoot(document.getElementById('root')!).render(<React.StrictMode><LeavePage /></React.StrictMode>)
} else if (!relayOAuthResultToOpener()) {
  ReactDOM.createRoot(document.getElementById('root')!).render(<React.StrictMode><App /></React.StrictMode>)
}
