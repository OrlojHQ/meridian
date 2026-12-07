import { Component, type ErrorInfo, type ReactNode } from "react";

type FallbackRender = (error: Error, reset: () => void) => ReactNode;

type ErrorBoundaryProps = {
  children: ReactNode;
  /** When this changes, any captured error is cleared so navigation recovers. */
  resetKey?: string;
  /** Optional custom fallback; defaults to a full recovery panel. */
  fallback?: ReactNode | FallbackRender;
  /** Shorter inline panel for a pane or embedded widget instead of a whole view. */
  compact?: boolean;
};

type ErrorBoundaryState = {
  error: Error | null;
};

function toError(value: unknown): Error {
  if (value instanceof Error) return value;
  return new Error(typeof value === "string" && value ? value : "Unexpected render error");
}

function errorSummary(error: Error): string {
  const name = error.name?.trim();
  const message = error.message?.trim();
  const combined = name && message ? `${name}: ${message}` : message || name || "Unexpected error";
  return combined.length > 400 ? `${combined.slice(0, 399)}…` : combined;
}

export class ErrorBoundary extends Component<ErrorBoundaryProps, ErrorBoundaryState> {
  state: ErrorBoundaryState = { error: null };

  static getDerivedStateFromError(error: unknown): ErrorBoundaryState {
    return { error: toError(error) };
  }

  componentDidCatch(error: Error, info: ErrorInfo) {
    // Surface the stack in Web Inspector / DevTools without breaking recovery.
    console.error("Meridian UI render error:", error, info.componentStack);
  }

  componentDidUpdate(prevProps: ErrorBoundaryProps) {
    if (this.state.error && prevProps.resetKey !== this.props.resetKey) {
      this.setState({ error: null });
    }
  }

  private reset = () => {
    this.setState({ error: null });
  };

  render() {
    const { error } = this.state;
    if (!error) return this.props.children;
    const { fallback, compact } = this.props;
    if (typeof fallback === "function") {
      return fallback(error, this.reset);
    }
    if (fallback !== undefined) {
      return fallback;
    }
    const detail = errorSummary(error);
    if (compact) {
      return (
        <div className="inline-error-boundary" role="alert">
          <p>This panel could not be displayed.</p>
          <p className="error-boundary-detail mono">{detail}</p>
          <div className="actions">
            <button type="button" onClick={this.reset}>Try again</button>
          </div>
        </div>
      );
    }
    return (
      <section className="app-error-boundary" role="alert" aria-labelledby="error-boundary-title">
        <div className="app-error-boundary-card">
          <h1 id="error-boundary-title">Something went wrong</h1>
          <p>
            This view ran into an unexpected error. Your Capsules and sessions on the Station are
            unaffected.
          </p>
          <pre className="error-boundary-detail">{detail}</pre>
          <div className="actions">
            <button type="button" className="primary-button" onClick={() => window.location.reload()}>
              Reload
            </button>
            <button type="button" onClick={this.reset}>
              Try again
            </button>
          </div>
        </div>
      </section>
    );
  }
}
