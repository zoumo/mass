import { createRoot } from 'react-dom/client'
import App from './App'
import { startObserverTelemetry } from './telemetry'
import './observe.css'

document.documentElement.classList.add('dark')
document.documentElement.dataset.theme = localStorage.getItem('superagent-web-theme') === 'b' ? 'b' : 'c'
void startObserverTelemetry()
createRoot(document.getElementById('app')!).render(<App />)
