import { createRoot } from 'react-dom/client'
import App from './App'
import { consoleRoute } from './observer'
import { startObserverTelemetry } from './telemetry'
import './observe.css'

const route = consoleRoute(location.href)
if (route && route.href !== location.href) history.replaceState(history.state, '', route.href)

document.documentElement.classList.add('dark')
document.documentElement.dataset.theme = localStorage.getItem('superagent-web-theme') === 'b' ? 'b' : 'c'
void startObserverTelemetry()
createRoot(document.getElementById('app')!).render(<App />)
